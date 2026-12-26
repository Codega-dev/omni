package main

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func writeSecretsFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secrets.env")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadSecretsUsesTheSecretsFile(t *testing.T) {
	p := writeSecretsFile(t, "JWT_SECRET=file-jwt\n"+retiredOperatorTokenName+"=file-admin\nGOOGLE_OAUTH_CLIENT_SECRET=file-google\nSERVER_SECRETS_KEY=file-key\nPGPASSWORD=file-pg\nB2_KEY_ID=file-b2\n", 0o600)
	sec := loadSecrets(p)
	want := Secrets{
		JWTSecret: "file-jwt", GoogleOAuthClientSecret: "file-google",
		ServerSecretsKey: "file-key", PGPassword: "file-pg",
	}
	if got := sec.Storage["B2_KEY_ID"]; got != "file-b2" {
		t.Errorf("Storage[B2_KEY_ID] = %q, want the file value", got)
	}
	sec.Storage = nil
	if !reflect.DeepEqual(sec, want) {
		t.Errorf("loadSecrets = %+v, want %+v", sec, want)
	}
}

// TestLoadSecretsToleratesTheRetiredOperatorEntry: a leftover entry for the
// removed credential rides into Storage like any unknown name (adapters
// read only the names they document), fills no Secrets field, and logs
// one line saying it is unused — never the value.
func TestLoadSecretsToleratesTheRetiredOperatorEntry(t *testing.T) {
	p := writeSecretsFile(t, "JWT_SECRET=file-jwt\n"+retiredOperatorTokenName+"=leftover-value\n", 0o600)
	out := captureLog(t)
	sec := loadSecrets(p)
	if got := sec.Storage[retiredOperatorTokenName]; got != "leftover-value" {
		t.Errorf("Storage[retired entry] = %q, want the tolerated file value", got)
	}
	if sec.JWTSecret != "file-jwt" {
		t.Errorf("JWTSecret = %q, want the file value", sec.JWTSecret)
	}
	assertRetiredWarning(t, out.String())
}

// TestLoadSecretsIgnoresARetiredOperatorEntryInTheEnvironment: the
// environment is never read, not even to warn. A stale export fills nothing
// and logs nothing, with or without a secrets file.
func TestLoadSecretsIgnoresARetiredOperatorEntryInTheEnvironment(t *testing.T) {
	const warning = "is set but is no longer used and can be deleted"

	t.Run("no secrets file", func(t *testing.T) {
		t.Setenv(retiredOperatorTokenName, "stale-export")
		out := captureLog(t)
		sec := loadSecrets(filepath.Join(t.TempDir(), "missing"))
		if _, ok := sec.Storage[retiredOperatorTokenName]; ok {
			t.Error("environment reached Storage")
		}
		if logged := out.String(); strings.Contains(logged, warning) {
			t.Errorf("environment was consulted for the retirement warning: %q", logged)
		}
		if logged := out.String(); strings.Contains(logged, "stale-export") {
			t.Errorf("log leaks the environment value: %q", logged)
		}
	})

	t.Run("secrets file without the retired key", func(t *testing.T) {
		t.Setenv(retiredOperatorTokenName, "stale-export")
		p := writeSecretsFile(t, "JWT_SECRET=file-jwt\n", 0o600)
		out := captureLog(t)
		sec := loadSecrets(p)
		if _, ok := sec.Storage[retiredOperatorTokenName]; ok {
			t.Error("environment reached Storage")
		}
		if logged := out.String(); strings.Contains(logged, warning) {
			t.Errorf("environment was consulted for the retirement warning: %q", logged)
		}
		if logged := out.String(); strings.Contains(logged, "stale-export") {
			t.Errorf("log leaks the environment value: %q", logged)
		}
		if sec.JWTSecret != "file-jwt" {
			t.Errorf("JWTSecret = %q, want the file value", sec.JWTSecret)
		}
	})
}

// captureLog redirects the standard logger into a buffer for the test and
// restores it after.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var out strings.Builder
	prev := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &out
}

// assertRetiredWarning requires the one-line retirement warning: it names
// the key but never the value.
func assertRetiredWarning(t *testing.T, logged string) {
	t.Helper()
	if !strings.Contains(logged, "is set but is no longer used and can be deleted") {
		t.Errorf("missing retirement warning in log output: %q", logged)
	}
	if strings.Contains(logged, "leftover-value") || strings.Contains(logged, "stale-export") {
		t.Errorf("warning leaks the value: %q", logged)
	}
}

func TestLoadSecretsIgnoresASecretSetOnlyInTheEnvironment(t *testing.T) {
	for _, k := range secretNames {
		t.Setenv(k, "env-"+k)
	}
	t.Setenv("B2_KEY_ID", "env-b2")
	p := writeSecretsFile(t, "# nothing here\n", 0o600)
	sec := loadSecrets(p)
	if sec.JWTSecret != "" || sec.GoogleOAuthClientSecret != "" ||
		sec.ServerSecretsKey != "" || sec.PGPassword != "" {
		t.Errorf("environment values reached the Secrets struct: %+v", sec)
	}
	if v, ok := sec.Storage["B2_KEY_ID"]; ok {
		t.Errorf("environment B2_KEY_ID reached storage credentials: %q", v)
	}
	if got := loadSecrets(); got.JWTSecret != "" {
		t.Errorf("with no secrets file at all, env JWT_SECRET leaked: %q", got.JWTSecret)
	}
}

func TestLoadSecretsFileWinsOverTheEnvironment(t *testing.T) {
	t.Setenv("JWT_SECRET", "env-jwt")
	p := writeSecretsFile(t, "JWT_SECRET=file-jwt\n", 0o600)
	if got := loadSecrets(p).JWTSecret; got != "file-jwt" {
		t.Errorf("JWTSecret = %q, want the file value", got)
	}
}

func TestLoadSecretsDoesNotWriteTheEnvironment(t *testing.T) {
	unsetEnv(t, "JWT_SECRET")
	unsetEnv(t, "B2_KEY_ID")
	p := writeSecretsFile(t, "JWT_SECRET=file-jwt\nB2_KEY_ID=file-b2\n", 0o600)
	loadSecrets(p)
	for _, k := range []string{"JWT_SECRET", "B2_KEY_ID"} {
		if v, set := os.LookupEnv(k); set {
			t.Errorf("loadSecrets exported %s=%q into the environment", k, v)
		}
	}
}

func TestLoadSecretsUsesTheFirstExistingFileOnly(t *testing.T) {
	first := writeSecretsFile(t, "JWT_SECRET=first\n", 0o600)
	second := writeSecretsFile(t, "JWT_SECRET=second\n"+retiredOperatorTokenName+"=second\n", 0o600)
	sec := loadSecrets(filepath.Join(t.TempDir(), "missing"), first, second)
	if sec.JWTSecret != "first" {
		t.Errorf("layers must not merge: %+v", sec)
	}
	if _, ok := sec.Storage[retiredOperatorTokenName]; ok {
		t.Errorf("layers must not merge: retired entry leaked from the second file: %+v", sec.Storage)
	}
}

func TestSecretsFromPairsKeepsServerSecretsOutOfStorage(t *testing.T) {
	sec := secretsFromPairs(map[string]string{"JWT_SECRET": " x ", "PGPASSWORD": "p", "AWS_ACCESS_KEY_ID": "a"})
	if sec.JWTSecret != "x" {
		t.Errorf("values must be trimmed, got %q", sec.JWTSecret)
	}
	if _, leaked := sec.Storage["JWT_SECRET"]; leaked {
		t.Error("a server secret must not be handed to the storage adapters")
	}
	if _, leaked := sec.Storage["PGPASSWORD"]; leaked {
		t.Error("PGPASSWORD must not be handed to the storage adapters")
	}
	if sec.Storage["AWS_ACCESS_KEY_ID"] != "a" {
		t.Error("a storage credential must reach Storage")
	}
}

func TestApplyDBPasswordOnlyFillsAnEmptyPassword(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgres://u@localhost/db")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Password = ""
	applyDBPassword(cfg, "from-file")
	if cfg.Password != "from-file" {
		t.Errorf("password = %q, want the secrets-file value", cfg.Password)
	}
	applyDBPassword(cfg, "other")
	if cfg.Password != "from-file" {
		t.Error("an existing password must not be replaced")
	}
}

// TestListenConnConfig: pool settings in the DSN must not reach the event
// listener's connection. Postgres refuses an unknown parameter, and the
// listener then never delivers a subscription event.
func TestListenConnConfig(t *testing.T) {
	pool, err := pgxpool.ParseConfig("postgres://omni@db.test/omni?pool_max_conns=16&pool_min_conns=2&application_name=omni")
	if err != nil {
		t.Fatal(err)
	}
	applyDBPassword(pool.ConnConfig, "from-file")
	pool.ConnConfig.Tracer = &queryTracer{}
	cfg := listenConnConfig(pool)
	for k := range cfg.RuntimeParams {
		if strings.HasPrefix(k, "pool_") {
			t.Errorf("pool setting %q would be sent to Postgres", k)
		}
	}
	if cfg.RuntimeParams["application_name"] != "omni" {
		t.Error("an ordinary Postgres parameter was lost")
	}
	if cfg.Password != "from-file" {
		t.Error("the listener does not use the secrets file's password")
	}
	if cfg.Tracer != nil || pool.ConnConfig.Tracer == nil {
		t.Error("only the pool's own config keeps the query tracer")
	}
}
