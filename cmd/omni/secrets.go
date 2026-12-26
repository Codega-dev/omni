package main

import (
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/iniconfig"
	"example.com/omni/internal/storage"
)

// secretsFilePaths is the lookup order for the server's secrets file:
// production first (rendered by `omni provision`, mode 0600, owned by
// omni-app), then the development .env in the working directory. The first
// file that exists is the only layer, like omni.ini.
var secretsFilePaths = []string{"/etc/omni/secrets.env", ".env"}

// Secrets is every secret the server process holds. It is loaded once at
// startup from the secrets file and handed to the code that needs a field;
// no secret is ever written to, or read from, the process environment.
//
// **invariant:** a field is filled only from the secrets file (or, for the
// DB-managed JWT secret, from the server_secrets table when the file leaves
// it empty). The process environment is never consulted.
type Secrets struct {
	// JWTSecret signs the SSO login JWTs (JWT_SECRET). Empty after
	// ensureServerSecrets means an ephemeral per-process key.
	JWTSecret string
	// GoogleOAuthClientSecret is the legacy Google OIDC client secret.
	GoogleOAuthClientSecret string
	// ServerSecretsKey seals the server_secrets rows (SERVER_SECRETS_KEY).
	ServerSecretsKey string
	// PGPassword is the database role's password (PGPASSWORD); applied to
	// the server's pools only when their DSN carries none.
	PGPassword string
	// Storage holds every other pair in the file, for the storage backends
	// (B2_KEY_ID, AWS_ACCESS_KEY_ID, ...). Each adapter reads only the names
	// it documents.
	Storage storage.Credentials
}

// secretNames lists the secrets-file keys the server itself consumes; they
// are kept out of Secrets.Storage.
var secretNames = []string{
	"JWT_SECRET", "GOOGLE_OAUTH_CLIENT_SECRET",
	"SERVER_SECRETS_KEY", "PGPASSWORD",
}

// secretsFromPairs maps secrets-file pairs onto the struct.
func secretsFromPairs(m map[string]string) Secrets {
	get := func(k string) string { return strings.TrimSpace(m[k]) }
	creds := storage.Credentials{}
	for k, v := range m {
		if !slices.Contains(secretNames, k) {
			creds[k] = v
		}
	}
	return Secrets{
		Storage:                 creds,
		JWTSecret:               get("JWT_SECRET"),
		GoogleOAuthClientSecret: get("GOOGLE_OAUTH_CLIENT_SECRET"),
		ServerSecretsKey:        get("SERVER_SECRETS_KEY"),
		PGPassword:              get("PGPASSWORD"),
	}
}

// loadSecrets reads the first of paths that exists (default
// secretsFilePaths) with iniconfig.Pairs, so nothing reaches the
// environment. No file yields the zero Secrets: a dev box with no secrets.
func loadSecrets(paths ...string) Secrets {
	if len(paths) == 0 {
		paths = secretsFilePaths
	}
	for _, p := range paths {
		m, ok := iniconfig.Pairs(p)
		if !ok {
			continue
		}
		warnLooseSecretsFile(p)
		warnRetiredOperatorToken(m)
		return secretsFromPairs(m)
	}
	return Secrets{}
}

// retiredOperatorTokenName is the secrets-file key of the removed operator
// credential. A leftover entry is tolerated (it lands in Storage like any
// unknown name, which adapters ignore) and only warned about once at start.
const retiredOperatorTokenName = "SUPER_ADMIN_TOKEN"

// warnRetiredOperatorToken logs once when the secrets file still carries the
// removed operator credential, which authenticates nobody. The process
// environment is not consulted; the line names no value.
func warnRetiredOperatorToken(m map[string]string) {
	if v, ok := m[retiredOperatorTokenName]; ok && strings.TrimSpace(v) != "" {
		log.Print("omni: SUPER_ADMIN_TOKEN is set but is no longer used and can be deleted")
	}
}

// applyDBPassword gives cfg the secrets file's PGPASSWORD when its DSN (and
// the driver's own defaults) left the password empty.
func applyDBPassword(cfg *pgx.ConnConfig, password string) {
	if cfg.Password == "" {
		cfg.Password = password
	}
}

// listenConnConfig is the config of the event listener's own connection: the
// pool's connection settings without its query tracer. It comes from the
// parsed pool config and never from the DSN text, because a DSN may carry
// pool settings (pool_max_conns) that only pgxpool understands — pgx.Connect
// sends them to Postgres, which refuses the connection — and may leave the
// password to the secrets file.
func listenConnConfig(pool *pgxpool.Config) *pgx.ConnConfig {
	cfg := pool.ConnConfig.Copy()
	cfg.Tracer = nil
	return cfg
}

// warnLooseSecretsFile logs when the secrets file is readable by group or
// other: it holds credentials and must be mode 0600. It stays quiet on a
// filesystem that cannot store a mode (see noModeStorage), where the warning
// could not be acted on.
func warnLooseSecretsFile(path string) {
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm()&0o077 == 0 {
		return
	}
	if abs, err := filepath.Abs(path); err == nil {
		if mi, err := os.ReadFile("/proc/self/mountinfo"); err == nil && noModeStorage(string(mi), abs) {
			return
		}
	}
	log.Printf("omni: secrets file %s is mode %04o; it holds credentials and should be 0600", path, fi.Mode().Perm())
}

// noModeStorage reports whether the filesystem holding the absolute path
// cannot store a Unix mode, given the text of /proc/self/mountinfo. That is
// a Windows drive mounted into WSL (9p, aname=drvfs) without the metadata
// option: every file reads 0777 and chmod changes nothing. The mount chosen
// is the one whose mount point is the longest prefix of path. Anything
// unparsable answers false.
func noModeStorage(mountinfo, path string) bool {
	bestLen := -1
	var fstype, super string
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		sep := slices.Index(fields, "-")
		if sep < 5 || len(fields) < sep+4 {
			continue
		}
		mp := unescapeMountField(fields[4])
		if !underMount(path, mp) || len(mp) <= bestLen {
			continue
		}
		bestLen = len(mp)
		fstype, super = fields[sep+1], fields[sep+3]
	}
	if bestLen < 0 || fstype != "9p" {
		return false
	}
	tokens := strings.FieldsFunc(super, func(r rune) bool { return r == ',' || r == ';' })
	return slices.Contains(tokens, "aname=drvfs") && !slices.Contains(tokens, "metadata")
}

// underMount reports whether path is the mount point or lies beneath it.
func underMount(path, mp string) bool {
	if mp == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == mp || strings.HasPrefix(path, mp+"/")
}

// unescapeMountField decodes the \NNN octal escapes mountinfo uses (a space
// is \040).
func unescapeMountField(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
