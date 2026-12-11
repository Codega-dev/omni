package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeSecretsDB is an in-memory server_secrets table.
type fakeSecretsDB struct{ rows map[string]string }

type fakeSecretRow struct {
	v  string
	ok bool
}

func (r fakeSecretRow) Scan(dest ...any) error {
	if !r.ok {
		return pgx.ErrNoRows
	}
	*(dest[0].(*string)) = r.v
	return nil
}

func (f *fakeSecretsDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.HasPrefix(sql, "INSERT INTO server_secrets"):
		if _, exists := f.rows[args[0].(string)]; !exists {
			f.rows[args[0].(string)] = args[1].(string)
		}
	case strings.HasPrefix(sql, "UPDATE server_secrets"):
		if f.rows[args[0].(string)] == args[2].(string) {
			f.rows[args[0].(string)] = args[1].(string)
		}
	case strings.HasPrefix(sql, "DELETE FROM server_secrets"):
		if _, exists := f.rows[args[0].(string)]; exists {
			delete(f.rows, args[0].(string))
			return pgconn.NewCommandTag("DELETE 1"), nil
		}
	}
	return pgconn.NewCommandTag(""), nil
}

func (f *fakeSecretsDB) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	v, ok := f.rows[args[0].(string)]
	return fakeSecretRow{v, ok}
}

// unsetEnv removes k from the environment for the test and restores it after.
func unsetEnv(t *testing.T, k string) {
	t.Helper()
	t.Setenv(k, "")
	os.Unsetenv(k)
}

func TestEnsureServerSecretsFillsTheStructAndNeverTouchesTheEnvironment(t *testing.T) {
	unsetEnv(t, "JWT_SECRET")
	unsetEnv(t, retiredOperatorTokenName)
	db := &fakeSecretsDB{rows: map[string]string{}}
	var sec Secrets
	if err := ensureServerSecrets(context.Background(), db, &sec); err != nil {
		t.Fatal(err)
	}
	if sec.JWTSecret == "" {
		t.Fatalf("the managed secret must be generated: %+v", sec)
	}
	for _, k := range []string{"JWT_SECRET", retiredOperatorTokenName} {
		if v, set := os.LookupEnv(k); set {
			t.Errorf("ensureServerSecrets wrote %s=%q to the environment", k, v)
		}
	}
	again := Secrets{}
	if err := ensureServerSecrets(context.Background(), db, &again); err != nil {
		t.Fatal(err)
	}
	if again.JWTSecret != sec.JWTSecret {
		t.Error("a second boot must reuse the stored value")
	}
}

// TestEnsureServerSecretsDeletesTheRetiredOperatorRow: a stale row from
// before the removal is deleted at start (and logged), so backups stop
// carrying a credential that no longer means anything. A second start
// deletes nothing.
func TestEnsureServerSecretsDeletesTheRetiredOperatorRow(t *testing.T) {
	unsetEnv(t, retiredOperatorTokenName)
	db := &fakeSecretsDB{rows: map[string]string{retiredOperatorRowName: "stale"}}
	var sec Secrets
	out := captureLog(t)
	if err := ensureServerSecrets(context.Background(), db, &sec); err != nil {
		t.Fatal(err)
	}
	if _, ok := db.rows[retiredOperatorRowName]; ok {
		t.Error("the retired row survived the start")
	}
	if !strings.Contains(out.String(), "deleted retired") {
		t.Errorf("missing deletion log line: %q", out.String())
	}
	out.Reset()
	if err := ensureServerSecrets(context.Background(), db, &sec); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "deleted retired") {
		t.Errorf("second start logged a deletion with no row present: %q", out.String())
	}
}

func TestEnsureServerSecretsFileValueWinsOverTheDatabase(t *testing.T) {
	db := &fakeSecretsDB{rows: map[string]string{"jwt_secret": "stored-jwt"}}
	sec := Secrets{JWTSecret: "from-file"}
	if err := ensureServerSecrets(context.Background(), db, &sec); err != nil {
		t.Fatal(err)
	}
	if sec.JWTSecret != "from-file" {
		t.Errorf("JWTSecret = %q, want the secrets-file value", sec.JWTSecret)
	}
	if db.rows["jwt_secret"] != "stored-jwt" {
		t.Error("a file-supplied secret must leave the stored row alone")
	}
}

func TestEnsureServerSecretsIgnoresAnEnvironmentOnlySecret(t *testing.T) {
	t.Setenv("JWT_SECRET", "env-only-jwt")
	t.Setenv(retiredOperatorTokenName, "env-only-admin")
	db := &fakeSecretsDB{rows: map[string]string{}}
	var sec Secrets
	if err := ensureServerSecrets(context.Background(), db, &sec); err != nil {
		t.Fatal(err)
	}
	if sec.JWTSecret == "env-only-jwt" {
		t.Fatalf("environment values leaked into the secrets: %+v", sec)
	}
}

func TestEnsureServerSecretsSealsWithKeyFromTheStruct(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	db := &fakeSecretsDB{rows: map[string]string{}}
	sec := Secrets{ServerSecretsKey: key}
	if err := ensureServerSecrets(context.Background(), db, &sec); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(db.rows["jwt_secret"], sealedPrefix) {
		t.Errorf("row not sealed: %q", db.rows["jwt_secret"])
	}
	if strings.Contains(db.rows["jwt_secret"], sec.JWTSecret) {
		t.Error("the stored row leaks the plaintext secret")
	}
}

func TestServerSecretSealing(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	sealed, err := sealServerSecret(key, "jwt_secret", "the-secret")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, sealedPrefix) || strings.Contains(sealed, "the-secret") {
		t.Fatalf("sealed value leaks or lacks its marker: %q", sealed)
	}
	if got, err := openServerSecret(key, "jwt_secret", sealed); err != nil || got != "the-secret" {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := openServerSecret(bytes.Repeat([]byte{8}, 32), "jwt_secret", sealed); err == nil {
		t.Error("a wrong key must not open a sealed value")
	}
	if _, err := openServerSecret(key, "other_row", sealed); err == nil {
		t.Error("a sealed value moved to another row must not open")
	}
}

func TestServerSecretsKeyParsing(t *testing.T) {
	good := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	if key, err := serverSecretsKey(good); err != nil || len(key) != 32 {
		t.Fatalf("a 32-byte base64 key: %v", err)
	}
	if key, err := serverSecretsKey(""); err != nil || key != nil {
		t.Fatalf("unset must mean plaintext storage, got %v, %v", key, err)
	}
	if _, err := serverSecretsKey(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Error("a short key must be refused, never treated as unset")
	}
}
