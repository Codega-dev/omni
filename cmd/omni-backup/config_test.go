package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigFrom_DefaultPGUserIsPostgres(t *testing.T) {
	cfg, err := loadConfigFrom(map[string]string{}, "kid", "appkey")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.PGUser != "postgres" {
		t.Errorf("PGUser = %q, want postgres (root maps to postgres via pg_ident)", cfg.PGUser)
	}
}

func TestLoadConfigFrom_PGUserIniWins(t *testing.T) {
	cfg, err := loadConfigFrom(map[string]string{"PGUSER": "omni-app"}, "kid", "appkey")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.PGUser != "omni-app" {
		t.Errorf("PGUser = %q, want ini value omni-app", cfg.PGUser)
	}
}

func TestLoadConfigFrom_DefaultBackupSock(t *testing.T) {
	cfg, err := loadConfigFrom(map[string]string{}, "kid", "appkey")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BackupSock != "/run/omni-backup/omni-backup.sock" {
		t.Errorf("BackupSock = %q, want /run/omni-backup/omni-backup.sock", cfg.BackupSock)
	}
}

func writeTestFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A B2 key set only in the environment is ignored; the same key in the
// secrets file is used.
func TestLoadConfigFiles_SecretsComeFromTheSecretsFileOnly(t *testing.T) {
	dir := t.TempDir()
	ini := writeTestFile(t, dir, "backup.ini", "B2_BACKUP_BUCKET = custom\n")
	t.Setenv("B2_BACKUP_KEY_ID", "env-id")
	t.Setenv("B2_BACKUP_APPLICATION_KEY", "env-key")

	noFile := filepath.Join(dir, "absent.env")
	if _, err := loadConfigFiles([]string{ini}, []string{noFile}); err == nil {
		t.Fatal("keys set only in the environment must not satisfy the config")
	}

	secrets := writeTestFile(t, dir, "backup.env", "B2_BACKUP_KEY_ID=file-id\nB2_BACKUP_APPLICATION_KEY=file-key\n")
	cfg, err := loadConfigFiles([]string{ini}, []string{noFile, secrets})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.B2KeyID != "file-id" || cfg.B2AppKey != "file-key" {
		t.Errorf("keys = %q/%q, want the secrets file's file-id/file-key", cfg.B2KeyID, cfg.B2AppKey)
	}
	if cfg.B2Bucket != "custom" {
		t.Errorf("bucket = %q, want ini value custom", cfg.B2Bucket)
	}
}

// loadConfigFiles must not write the secrets it reads into the environment.
func TestLoadConfigFiles_DoesNotTouchEnvironment(t *testing.T) {
	dir := t.TempDir()
	secrets := writeTestFile(t, dir, "backup.env", "B2_BACKUP_KEY_ID=file-id\nB2_BACKUP_APPLICATION_KEY=file-key\n")
	for _, k := range []string{"B2_BACKUP_KEY_ID", "B2_BACKUP_APPLICATION_KEY"} {
		t.Setenv(k, "") // registers the restore; then start from truly unset
		os.Unsetenv(k)
	}
	if _, err := loadConfigFiles(nil, []string{secrets}); err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, k := range []string{"B2_BACKUP_KEY_ID", "B2_BACKUP_APPLICATION_KEY"} {
		if v, set := os.LookupEnv(k); set {
			t.Errorf("%s leaked into the environment: %q", k, v)
		}
	}
}
