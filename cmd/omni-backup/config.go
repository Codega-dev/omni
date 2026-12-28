package main

import (
	"fmt"
	"strconv"
	"strings"

	"example.com/omni/internal/iniconfig"
)

// backupConfigPaths is the lookup order for non-secret configuration.
// Production first, then the repo fallback for dev.
var backupConfigPaths = []string{
	"/etc/omni/backup.ini",
	"configs/backup.ini",
}

// backupSecretsPaths is the lookup order for the B2 secrets file: the
// provisioner-rendered production file (mode 0600), then the development
// .env in the working directory. The first that exists is the only one read.
var backupSecretsPaths = []string{
	"/etc/omni/backup.env",
	".env",
}

// defaultBackupBucket is the checked-in B2 bucket name (config, not a
// secret — a new B2 account creates exactly this bucket).
const defaultBackupBucket = "codega-backup"

// Config holds the runtime configuration for omni-backup.
//
// Separation rule (relay pattern): every field except the two B2 secrets
// comes from the config file (or a hardcoded default) — never from the
// environment. B2KeyID and B2AppKey are the secrets: they come from
// B2_BACKUP_KEY_ID / B2_BACKUP_APPLICATION_KEY in the secrets file
// (/etc/omni/backup.env, rendered from the secret manager) — never from the
// environment and never from the ini.
// B2Bucket is config: it comes from the B2_BACKUP_BUCKET ini key (default
// codega-backup), and the environment is never consulted for it.
//
// **invariant:** B2KeyID, B2AppKey, and B2Bucket are non-empty after loadConfig returns.
type Config struct {
	B2KeyID    string
	B2AppKey   string
	B2Bucket   string
	B2Prefix   string
	PGHost     string
	PGUser     string
	PGDatabase string
	PathsDir   string
	StateFile  string
	// BackupSock is the on-demand pre-migration backup socket
	// (BACKUP_SOCK ini key).
	BackupSock       string
	PgBackRestConfig string
	PgDataDir        string
	PgUnit           string
	// PgBackRestConfig is where pgBackRest's config file lives
	// (PGBACKREST_CONFIG ini key, default /etc/pgbackrest/pgbackrest.conf).
	// PgDataDir is the PostgreSQL data directory pgBackRest backs up
	// (PGDATA ini key, default /var/lib/pgsql/18/data).
	// PgUnit is the systemd unit name (PG_UNIT ini key, default
	// postgresql-18.service).
	// AuditArchiveRetentionYears is the total off-site retention window
	// for cold audit months in years (AUDIT_ARCHIVE_RETENTION_YEARS ini
	// key, default 7 matching the hot-DB detach window). 1..30
	// accepted; garbage falls back to the default, never unbounded.
	AuditArchiveRetentionYears int
}

func loadConfig() (Config, error) {
	return loadConfigFiles(backupConfigPaths, backupSecretsPaths)
}

// firstPairs reads the first of paths that exists, without touching the
// environment.
func firstPairs(paths []string) map[string]string {
	for _, p := range paths {
		if v, ok := iniconfig.Pairs(p); ok {
			return v
		}
	}
	return map[string]string{}
}

// loadConfigFiles reads the ini from iniPaths and the B2 secrets from
// secretsPaths (first existing file of each).
func loadConfigFiles(iniPaths, secretsPaths []string) (Config, error) {
	secrets := firstPairs(secretsPaths)
	return loadConfigFrom(
		firstPairs(iniPaths),
		strings.TrimSpace(secrets["B2_BACKUP_KEY_ID"]),
		strings.TrimSpace(secrets["B2_BACKUP_APPLICATION_KEY"]),
	)
}

// loadConfigFrom is the pure core of loadConfig: values holds the ini pairs,
// the remaining args the already-trimmed B2 secrets from the secrets file
// ("" = unset). Non-secret fields come from values or a hardcoded default;
// the environment is never consulted for them. Exported only for tests
// (same package).
func loadConfigFrom(values map[string]string, keyID, appKey string) (Config, error) {
	if values == nil {
		values = map[string]string{}
	}
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}

	// Ini key B2_BACKUP_BUCKET, else the checked-in default. The
	// environment is deliberately NOT consulted (ini-authoritative).
	bucket := get("B2_BACKUP_BUCKET")
	if bucket == "" {
		bucket = defaultBackupBucket
	}

	c := Config{
		B2KeyID:          keyID,
		B2AppKey:         appKey,
		B2Bucket:         bucket,
		PGHost:           withDefault(get("PGHOST"), "/var/run/postgresql"),
		PGUser:           withDefault(get("PGUSER"), "postgres"),
		PGDatabase:       withDefault(get("PGDATABASE"), "omni"),
		PathsDir:         withDefault(get("PATHS_DIR"), "/etc/omni-backup/paths.d"),
		StateFile:        withDefault(get("STATE_FILE"), "/var/lib/omni-backup/state.json"),
		BackupSock:       withDefault(get("BACKUP_SOCK"), "/run/omni-backup/omni-backup.sock"),
		PgBackRestConfig: withDefault(get("PGBACKREST_CONFIG"), "/etc/pgbackrest/pgbackrest.conf"),
		PgDataDir:        withDefault(get("PGDATA"), "/var/lib/pgsql/18/data"),
		PgUnit:           withDefault(get("PG_UNIT"), pgUnitDefault()),
		// Archive retention: ini years in 1..30, else the 7-year default.
		AuditArchiveRetentionYears: 7,
	}
	// Prefix: preferred ini key B2_PREFIX, legacy B2_BACKUP_PREFIX accepted
	// as an ini fallback for operators migrating from env-based configs.
	// The environment is deliberately NOT consulted (ini-authoritative).
	if raw := get("B2_PREFIX"); raw != "" {
		c.B2Prefix = raw
	} else if raw := get("B2_BACKUP_PREFIX"); raw != "" {
		c.B2Prefix = raw
	} else {
		c.B2Prefix = "backups"
	}
	if raw := get("AUDIT_ARCHIVE_RETENTION_YEARS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 30 {
			c.AuditArchiveRetentionYears = n
		}
	}
	if c.B2KeyID == "" || c.B2AppKey == "" {
		return Config{}, fmt.Errorf("B2_BACKUP_KEY_ID and B2_BACKUP_APPLICATION_KEY must be set in the secrets file (/etc/omni/backup.env, rendered from the secret manager); B2_BACKUP_BUCKET lives in backup.ini (default " + defaultBackupBucket + ")")
	}
	return c, nil
}

func withDefault(v, def string) string {
	if v != "" {
		return v
	}
	return def
}
