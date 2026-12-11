package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"example.com/omni/platform"
)

// Checked-in B2 bucket names (config, not secrets — a new B2 account creates
// exactly these). They live in the ini files (omni.ini B2_BUCKET,
// backup.ini B2_BACKUP_BUCKET); the secret manager carries no bucket rows.
const (
	defaultFilesBucket  = "codega-files"
	defaultDeployBucket = "codega-deploy"
	defaultBackupBucket = "codega-backup"
)

// runProvision is the `omni provision` subcommand: the single, idempotent,
// root one-shot that brings the whole appliance up on boot and then exits.
// systemd (Restart=/WatchdogSec=) keeps the services alive afterwards — this
// process does setup only and never becomes a daemon.
//
// It is deliberately two halves around one hard gate:
//
//  1. Gating phases — secrets, Postgres, TLS, restore-if-empty, then start the
//     server and WAIT until it answers. Only when the server is healthy do we
//     sd_notify(READY=1): that is the moment boot is "done" and the <30s
//     readiness contract is satisfied. A cold restore of a large database can
//     push this out, and that is fine — a from-backup boot was always a
//     minutes story, never the 30s one.
//
//  2. Best-effort phase — read the desired plugin roster from the now-healthy
//     server and converge it (install RPM, enable unit). A plugin that will
//     not come up is logged and left reporting unhealthy; it never fails the
//     provisioner and never tears down the running server. "Server up" is the
//     success criterion; plugins are reported, not required — otherwise one
//     broken plugin could gate the whole box.
//
// Every step is safe to re-run: `systemctl start omni-provision` on a live box
// re-converges it. That idempotent re-run is what replaces a standing timer.
func runProvision(_ []string) {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// One overall deadline so a genuinely stuck box fails loudly instead of
	// spinning forever. Generous, because a cold restore can be slow.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	serverURL := localBase()

	// Secrets are downloaded once and shared with the TLS step (which needs
	// the DO token). An empty map means "no Doppler token" — a dev box
	// or an already-provisioned golden image — in which case the Doppler-derived
	// steps no-op and we trust what is already on disk. Configuration
	// (domain, certbot email) comes from loadServerConfig(), never Doppler.
	secrets := map[string]string{}

	// --- Gating phases: must succeed (with retry) before the server is up. ---
	mustStep(ctx, log, "secrets", func(ctx context.Context) error {
		m, err := ensureSecrets(ctx)
		if err != nil {
			return err
		}
		for k, v := range m {
			secrets[k] = v
		}
		return nil
	})
	mustStep(ctx, log, "postgres", ensurePostgres)
	mustStep(ctx, log, "backup-ini", func(ctx context.Context) error {
		return ensureBackupIni(loadServerConfig().domain())
	})
	mustStep(ctx, log, "tls", func(ctx context.Context) error { return ensureTLS(ctx, secrets) })
	mustStep(ctx, log, "restore", func(ctx context.Context) error {
		// omni-backup is Type=notify: `systemctl start` blocks until it has
		// checked B2 and restored an *empty* database (never over a populated
		// one), then signals READY. Restore-before-serve lives here.
		return startUnit(ctx, "omni-backup.service")
	})
	mustStep(ctx, log, "server", func(ctx context.Context) error {
		if err := startUnit(ctx, "omni.service"); err != nil {
			return err
		}
		// The server self-migrates and self-bootstraps on boot; /metrics answers
		// 200 with no auth once the listener is up — our liveness gate.
		return awaitHealthy(ctx, serverURL+"/metrics")
	})

	// The server answers: boot is done. Tell systemd now, BEFORE plugins, so a
	// slow plugin can never extend the readiness window — only a slow restore
	// (above) can, which is the accepted from-backup case.
	sdNotify("READY=1")
	sdNotify("STATUS=server healthy; converging plugins")
	log.Info("server healthy — boot complete; converging plugins (best-effort)")

	// --- Best-effort phase: plugins never gate readiness. ---
	// Plugin RPMs install directly from the configured open dnf repo
	// (packaging/omni.repo); no credentials, no B2 download.
	if err := convergePlugins(ctx, log, serverURL); err != nil {
		log.Warn("plugin convergence incomplete", "err", err)
	}
	sdNotify("STATUS=provision complete")
	log.Info("provision complete")
}

// step runs fn with capped exponential backoff until it succeeds, ctx expires,
// or fn returns a fatalError. Retrying a fatal error (a rejected Doppler token,
// a missing secret) just burns the deadline, so those short-circuit; everything
// else (Postgres not up yet, a unit still starting) is transient and retried.
func step(ctx context.Context, log *slog.Logger, name string, fn func(context.Context) error) error {
	sdNotify("STATUS=" + name)
	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second
	for attempt := 1; ; attempt++ {
		err := fn(ctx)
		if err == nil {
			log.Info("step ok", "step", name)
			return nil
		}
		var fe *fatalError
		if errors.As(err, &fe) {
			return err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%s: deadline exceeded: %w", name, err)
		}
		log.Warn("step failed; retrying", "step", name, "attempt", attempt, "backoff", backoff.String(), "err", err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return fmt.Errorf("%s: deadline exceeded: %w", name, err)
		}
		if backoff < maxBackoff {
			if backoff *= 2; backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// mustStep runs a gating step and exits the process on failure — with the
// current phase reported to systemd via STATUS so `systemctl status
// omni-provision` shows exactly where a stuck boot died.
func mustStep(ctx context.Context, log *slog.Logger, name string, fn func(context.Context) error) {
	if err := step(ctx, log, name, fn); err != nil {
		sdNotify("STATUS=FAILED at " + name + ": " + err.Error())
		log.Error("provision failed", "step", name, "err", err)
		os.Exit(1)
	}
}

// fatalError marks an error the retry loop should not retry.
type fatalError struct{ err error }

func (e *fatalError) Error() string       { return e.err.Error() }
func (e *fatalError) Unwrap() error       { return e.err }
func fatal(format string, a ...any) error { return &fatalError{fmt.Errorf(format, a...)} }

// dopplerTokenPath is the one injected secret: Doppler's bootstrap service
// token, written once by cloud-init (root, mode 0600). The provisioner reads
// it from this file — never from its own environment.
var dopplerTokenPath = "/etc/omni/doppler.token"

// serverSecretsOwner owns /etc/omni/secrets.env: the server reads that file
// itself (it is no longer loaded into its environment by systemd), so it must
// be readable by omni-app and by nobody else.
const serverSecretsOwner = "omni-app"

// readDopplerToken returns the token in path, trimmed. A missing file is a
// dev box or an already-provisioned golden image: "" and no error.
func readDopplerToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read doppler token: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// dopplerDownloadCmd builds the `doppler secrets download` command. The token
// reaches the CLI through the child's own environment (the CLI's only
// non-argv channel); the provisioner's environment is neither read nor
// changed, and any DOPPLER_TOKEN it inherited is dropped.
func dopplerDownloadCmd(ctx context.Context, token string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "doppler", "secrets", "download", "--no-file", "--format", "env")
	for _, kv := range platform.Environ() {
		if !strings.HasPrefix(kv, "DOPPLER_TOKEN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "DOPPLER_TOKEN="+token)
	return cmd
}

// chownToUser makes path owned by the named user and that user's primary group.
func chownToUser(path, name string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return fatal("secrets file %s: %v", path, err)
	}
	uid, uerr := strconv.Atoi(u.Uid)
	gid, gerr := strconv.Atoi(u.Gid)
	if uerr != nil || gerr != nil {
		return fatal("secrets file %s: user %s has a non-numeric id", path, name)
	}
	return os.Chown(path, uid, gid)
}

// ensureSecrets pulls every secret from Doppler with the one bootstrap token
// in dopplerTokenPath and renders the per-service secrets files (never the
// environment). This is the whole point of the simplification: one token in,
// N scoped files out — replacing create-vm.sh's envsubst that baked ~18
// secrets into cloud-init.
//
// Non-secret configuration lives in the ini files (configs/omni.ini,
// /etc/omni/omni.ini) and is never rendered here: provision must never
// demand DOMAIN or GOOGLE_OAUTH_CLIENT_ID from Doppler and must not
// clobber /etc/omni/omni.ini.
//
// Returns an empty map (and writes nothing) when no token file is present: that
// is a dev box or an already-provisioned golden image, where the files on disk
// are authoritative and must not be clobbered. DOPPLER_TOKEN in the
// environment is not a token source.
func ensureSecrets(ctx context.Context) (map[string]string, error) {
	token, err := readDopplerToken(dopplerTokenPath)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, nil
	}
	raw, err := dopplerDownloadCmd(ctx, token).Output()
	if err != nil {
		return nil, fmt.Errorf("doppler download: %w", err)
	}
	s := parseEnv(string(raw))

	// secrets.env: read by the server itself (omni-app), mode 0600 — the
	// genuinely-secret values only. JWT_SECRET is NOT here: the server
	// generates and persists it in the DB (see ensureServerSecrets), so it
	// rides the backup instead of being injected. The B2 bucket name and the
	// OAuth client id are not secrets and live in omni.ini (configs/omni.ini).
	if err := writeEnvFile("/etc/omni/secrets.env", 0o600, s, []kv{
		{"B2_KEY_ID", "B2_FILES_KEY_ID"},
		{"B2_APP_KEY", "B2_FILES_APP_KEY"},
		{"GOOGLE_OAUTH_CLIENT_SECRET", "GOOGLE_OAUTH_CLIENT_SECRET"},
	}); err != nil {
		return nil, err
	}
	// MCI_CHAT_TOKEN is consumed by the server process itself (see
	// chatbridge.go) but is optional: without it the chat bridge simply
	// offers no upstream auth. A missing key must never fail provisioning,
	// so it is appended only when present.
	// SERVER_SECRETS_KEY seals the server_secrets rows (the JWT key) so a
	// database backup alone yields no usable secret
	// (serversecrets.go). Optional: without it the row stays plaintext.
	if err := appendEnvKeysOptional("/etc/omni/secrets.env", 0o600, s, []kv{
		{"MCI_CHAT_TOKEN", "MCI_CHAT_TOKEN"},
		{"SERVER_SECRETS_KEY", "SERVER_SECRETS_KEY"},
	}); err != nil {
		return nil, err
	}
	if err := chownToUser("/etc/omni/secrets.env", serverSecretsOwner); err != nil {
		return nil, err
	}
	// backup.env: read by omni-backup (root), mode 0600. Keys only — the
	// backup bucket is config and lives in backup.ini (checked-in default);
	// still required/fatal when a key is missing.
	if err := writeEnvFile("/etc/omni/backup.env", 0o600, s, []kv{
		{"B2_BACKUP_KEY_ID", "B2_BACKUP_KEY_ID"},
		{"B2_BACKUP_APPLICATION_KEY", "B2_BACKUP_APP_KEY"},
	}); err != nil {
		return nil, err
	}
	// Plugin secrets are optional by design: every production secret gets a
	// secret-manager path, but a missing plugin key means that plugin
	// registers needs-configuration — never a failed provision. Each plugin
	// gets its own scoped env file (0600 root) instead of a manual drop-in.
	if err := writeEnvFileOptional("/etc/omni/comms-plugin.secrets", 0o600, s, []kv{
		{"COMMS_SMTP_PASSWORD", "COMMS_SMTP_PASSWORD"},
		{"COMMS_IMAP_PASSWORD", "COMMS_IMAP_PASSWORD"},
		{"COMMS_TWILIO_TOKEN", "COMMS_TWILIO_TOKEN"},
		{"COMMS_WHATSAPP_TOKEN", "COMMS_WHATSAPP_TOKEN"},
	}); err != nil {
		return nil, err
	}
	// The plugins' database URLs are configuration (their ini files) and
	// use peer auth in prod, so they need no secret. A passworded role
	// sets <PLUGIN>_DATABASE_PASSWORD in Doppler; it renders as PGPASSWORD,
	// which the driver applies because the ini URL carries no password.
	if err := writeEnvFileOptional("/etc/omni/search-plugin.secrets", 0o600, s, []kv{
		{"LLM_API_KEY", "LLM_API_KEY"},
		{"PGPASSWORD", "SEARCH_DATABASE_PASSWORD"},
	}); err != nil {
		return nil, err
	}
	if err := writeEnvFileOptional("/etc/omni/relay-plugin.secrets", 0o600, s, []kv{
		{"PGPASSWORD", "RELAY_DATABASE_PASSWORD"},
	}); err != nil {
		return nil, err
	}
	// s is the full Doppler map for later steps (TLS, RPM download) to use.
	// Configuration (DOMAIN, CERTBOT_EMAIL, GOOGLE_OAUTH_CLIENT_ID) comes
	// from loadServerConfig(), never from Doppler.
	return s, nil
}

// backupIniPath is the installed backup agent config scoped per customer.
const backupIniPath = "/etc/omni/backup.ini"

// renderBackupIniPrefix returns existing with an unscoped "backups" B2 prefix
// rewritten to "backups/<domain>" so every customer droplet isolates its DB
// dumps, pre-migration dumps, audit archives, and backed-up paths in
// codega-backup. Already-scoped or absent prefixes pass through unchanged.
func renderBackupIniPrefix(existing, domain string) string {
	lines := strings.Split(existing, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key != "B2_PREFIX" && key != "B2_BACKUP_PREFIX" {
			continue
		}
		if strings.TrimSpace(v) != "backups" {
			continue
		}
		// Preserve any leading comment/indent? Keep it simple: rewrite as
		// "<KEY> = backups/<domain>".
		lines[i] = key + " = backups/" + domain
		changed = true
	}
	if !changed {
		return existing
	}
	return strings.Join(lines, "\n")
}

// ensureBackupIni scopes /etc/omni/backup.ini to this droplet's domain:
// a default "backups" prefix becomes "backups/<domain>". Idempotent and a
// no-op when the file is absent (dev box) or already scoped.
func ensureBackupIni(domain string) error {
	data, err := os.ReadFile(backupIniPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	updated := renderBackupIniPrefix(string(data), domain)
	if updated == string(data) {
		return nil
	}
	return os.WriteFile(backupIniPath, []byte(updated), 0o644)
}

// pgDeps is the seam the PostgreSQL half of provision runs through: existence
// checks, file reads/writes, and subprocesses. Production passes the live
// implementations; tests pass fakes. Every path and unit name in this half
// comes from pglayout.go — nothing here spells a data dir, a setup command,
// or a unit name.
type pgDeps struct {
	exists    func(string) bool
	readFile  func(string) ([]byte, error)
	writeFile func(string, []byte, os.FileMode) error
	run       func(context.Context, string, ...string) error
	// psql runs script as the postgres peer superuser. A field (not a
	// method on run) because the live path pipes the script over stdin,
	// which a bare argv recorder cannot carry.
	psql func(context.Context, string, string) error
}

// livePGDeps wires the real filesystem and subprocesses.
func livePGDeps() pgDeps {
	return pgDeps{
		exists:    fileExists,
		readFile:  os.ReadFile,
		writeFile: os.WriteFile,
		run:       run,
		psql:      psqlAsPostgres,
	}
}

// ensurePostgres initialises the data directory on a bare box (a golden image
// already has one), ensures TimescaleDB preloading, starts the service, and
// waits for it to accept connections.
// The omni-app role and omni database are created by the RPM's %post — not here.
func ensurePostgres(ctx context.Context) error {
	return ensurePostgresWith(ctx, livePGDeps())
}

// ensurePostgresWith is ensurePostgres through deps, so tests can drive every
// branch with fakes. Behaviour: a fresh box runs postgresql-18-setup initdb,
// edits the 18 data dir's files, and drives the postgresql-18 unit; an
// already-initialised 18 box is left alone (no initdb, no restarts, no file
// writes). A box with a populated legacy distro-16 data dir and no 18 cluster
// stops with the upgrade error below — provision never initdbs an empty 18
// cluster beside a live 16 one.
func ensurePostgresWith(ctx context.Context, deps pgDeps) error {
	fresh := !deps.exists(pgVersionFile(pgDataDir))
	if fresh {
		if deps.exists(pgVersionFile(legacyPGDataDir)) {
			return fatal("found a populated distro PostgreSQL 16 data dir at %s "+
				"with no PostgreSQL 18 cluster at %s: this box still runs the "+
				"distro PostgreSQL 16 — upgrade it first (see "+
				"docs/kb/deployment.md, \"Upgrading a box from the distro "+
				"PostgreSQL 16\"); refusing to initdb an empty 18 cluster "+
				"beside the live 16 one", legacyPGDataDir, pgDataDir)
		}
		if err := deps.run(ctx, pgSetupBin, "--initdb"); err != nil {
			return err
		}
	}
	modified, err := ensureSharedPreloadTimescaleWith(deps, pgConfPath())
	if err != nil {
		return err
	}
	if err := deps.run(ctx, "systemctl", "enable", "--now", pgUnit); err != nil {
		return err
	}
	if err := deps.run(ctx, pgBin("pg_isready"), "-q"); err != nil {
		return err
	}
	if modified && !fresh {
		if err := deps.run(ctx, "systemctl", "restart", pgUnit); err != nil {
			return err
		}
		if err := deps.run(ctx, pgBin("pg_isready"), "-q"); err != nil {
			return err
		}
	}
	return ensureRoleWith(ctx, deps)
}

// ensureSharedPreloadTimescale ensures confPath contains
// shared_preload_libraries = 'timescaledb'. Reports whether it modified the
// file. Idempotent; missing file is a no-op (not initialised yet).
func ensureSharedPreloadTimescale(confPath string) (bool, error) {
	return ensureSharedPreloadTimescaleWith(livePGDeps(), confPath)
}

// ensureSharedPreloadTimescaleWith is ensureSharedPreloadTimescale through deps.
func ensureSharedPreloadTimescaleWith(deps pgDeps, confPath string) (bool, error) {
	data, err := deps.readFile(confPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if strings.Contains(string(data), "timescaledb") {
		return false, nil
	}
	line := "\nshared_preload_libraries = 'timescaledb'\n"
	if err := deps.writeFile(confPath, append(data, []byte(line)...), 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// ensureRole creates the omni-app role, the omni database, the ltree and
// timescaledb extensions, the plugin roles/databases, and the peer-auth
// HBA lines — all idempotent. The RPM's %post does this too,
// but only when Postgres happens to be running at install time; on a bare-OS
// boot it is not (cloud-init.sh installs the RPM before Postgres is up), so
// provision owns it to stay self-contained. A no-op on a restored/golden box.
func ensureRole(ctx context.Context) error {
	return ensureRoleWith(ctx, livePGDeps())
}

// ensureRoleWith is ensureRole through deps.
func ensureRoleWith(ctx context.Context, deps pgDeps) error {
	// ON_ERROR_STOP=0 + the \gexec conditional keep this a no-op when the role
	// and database already exist; the role is cluster-level, so it survives the
	// drop/recreate a later restore does to the omni database.
	create := `DO $$ BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'omni-app') THEN
        CREATE ROLE "omni-app" LOGIN;
    END IF;
END $$;
SELECT 'CREATE DATABASE omni OWNER "omni-app"'
    WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'omni')\gexec`
	if err := deps.psql(ctx, "postgres", create); err != nil {
		return fmt.Errorf("create role/db: %w", err)
	}
	if err := deps.psql(ctx, "omni", "CREATE EXTENSION IF NOT EXISTS ltree"); err != nil {
		return fmt.Errorf("ensure ltree: %w", err)
	}
	if err := deps.psql(ctx, "omni", "CREATE EXTENSION IF NOT EXISTS timescaledb"); err != nil {
		return fmt.Errorf("ensure timescaledb: %w", err)
	}
	for _, rr := range []struct{ role, db string }{
		{"omni-search", "omni_search"},
		{"omni-relay", "omni_relay"},
	} {
		q := fmt.Sprintf(`DO $$ BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%s') THEN
        CREATE ROLE "%s" LOGIN;
    END IF;
END $$;
SELECT 'CREATE DATABASE %s OWNER "%s"'
    WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '%s')\gexec`,
			rr.role, rr.role, rr.db, rr.role, rr.db)
		if err := deps.psql(ctx, "postgres", q); err != nil {
			return fmt.Errorf("create %s role/db: %w", rr.role, err)
		}
	}
	return ensureHBAPeerWith(ctx, deps)
}

// psqlAsPostgres runs a script as the postgres peer superuser (root → postgres
// via runuser), the same path the RPM %post uses.
func psqlAsPostgres(ctx context.Context, db, script string) error {
	cmd := exec.CommandContext(ctx, "runuser", "-l", "postgres", "-c",
		pgBin("psql")+" -w -v ON_ERROR_STOP=0 -q "+db)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ensureHBAPeer configures peer auth: the omni_root ident map (OS root and
// postgres to Postgres postgres) plus peer lines for postgres (via the map),
// omni-app, omni-search, and omni-relay. Idempotent — adds only missing lines,
// then reloads.
func ensureHBAPeer(ctx context.Context) error {
	return ensureHBAPeerWith(ctx, livePGDeps())
}

// ensureHBAPeerWith is ensureHBAPeer through deps.
func ensureHBAPeerWith(ctx context.Context, deps pgDeps) error {
	hba := pgHBAPath()
	ident := pgIdentPath()
	if data, err := deps.readFile(ident); err == nil {
		var missing []string
		for _, want := range []string{
			"omni_root root postgres",
			"omni_root postgres postgres",
		} {
			if !strings.Contains(string(data), want) {
				missing = append(missing, want+"\n")
			}
		}
		if len(missing) > 0 {
			if err := deps.writeFile(ident, append(data, []byte(strings.Join(missing, ""))...), 0o600); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	data, err := deps.readFile(hba)
	if err != nil {
		return nil // not initialised yet; nothing to edit
	}
	want := []string{
		"local   all             postgres                                peer map=omni_root",
		"local   all             omni-app                                peer",
		"local   all             omni-search                             peer",
		"local   all             omni-relay                              peer",
	}
	var absent []string
	for _, line := range want {
		if !strings.Contains(string(data), line) {
			absent = append(absent, line)
		}
	}
	if len(absent) == 0 {
		return nil
	}
	var b strings.Builder
	for _, line := range absent {
		b.WriteString(line + "\n")
	}
	b.Write(data)
	if err := deps.writeFile(hba, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return deps.run(ctx, "systemctl", "reload", pgUnit)
}

// ensureTLS issues a wildcard cert via Let's Encrypt DNS-01 when none is on
// disk; an existing live cert (present in a golden image, or restored) short-
// circuits. Restoring/uploading the cert tarball to B2 — provision.sh's cache
// that avoids re-issuing on every cold deploy — is a follow-up; a fresh issue
// works, just slower and subject to LE rate limits on repeated bare-OS boots.
//
// Domain and certbot email come from loadServerConfig() (ini-only); only
// DO_API_TOKEN is read from Doppler secrets.
//
// Either way it then hands the certificate to the server without making the
// key readable to anyone else (see secureTLS).
func ensureTLS(ctx context.Context, s map[string]string) error {
	if len(s) == 0 {
		return nil // no Doppler: pre-provisioned/dev box, trust disk
	}
	cfg := loadServerConfig()
	domain := cfg.domain()
	certbotEmail := cfg.CertbotEmail
	if !fileExists("/etc/letsencrypt/live/" + domain + "/fullchain.pem") {
		if err := issueCert(ctx, s, domain, certbotEmail); err != nil {
			return err
		}
	}
	return secureTLS(ctx, domain)
}

// issueCert runs certbot's DNS-01 wildcard issue for domain.
func issueCert(ctx context.Context, s map[string]string, domain, certbotEmail string) error {
	token := s["DO_API_TOKEN"]
	if token == "" {
		return fatal("DO_API_TOKEN missing; cannot issue TLS cert for %s", domain)
	}
	if err := os.MkdirAll("/etc/letsencrypt", 0o755); err != nil {
		return err
	}
	creds := "/etc/letsencrypt/do-credentials.ini"
	if err := os.WriteFile(creds, []byte("dns_digitalocean_token = "+token+"\n"), 0o600); err != nil {
		return err
	}
	return run(ctx, "certbot", "certonly",
		"--dns-digitalocean",
		"--dns-digitalocean-credentials", creds,
		"--dns-digitalocean-propagation-seconds", "60",
		"-d", domain, "-d", "*."+domain,
		"--non-interactive", "--agree-tos", "-m", certbotEmail)
}

// The server reads its certificate through systemd credentials: systemd,
// as root, copies the files into the unit's private /run/credentials/
// directory at start, so omni-app never needs read access to
// /etc/letsencrypt. The deprecated provision.sh made the whole archive
// world-readable instead, which handed the TLS private key to every local
// account (each plugin runs as its own user).
const (
	omniTLSDropIn     = "/etc/systemd/system/omni.service.d/tls.conf"
	omniTLSRenewHook  = "/etc/letsencrypt/renewal-hooks/deploy/restart-omni.sh"
	letsEncryptConfig = "/etc/letsencrypt"
)

// secureTLS points omni.service at domain's certificate as credentials,
// takes back the world-read bits an older provisioner granted, and makes
// renewals restart the server (credentials are copied at start, so a renewed
// certificate reaches it only through a restart).
func secureTLS(ctx context.Context, domain string) error {
	if err := os.MkdirAll(filepath.Dir(omniTLSDropIn), 0o755); err != nil {
		return err
	}
	if err := writeFileMode(omniTLSDropIn, []byte(tlsCredentialDropIn(domain)), 0o644); err != nil {
		return err
	}
	for _, dir := range []string{"live", "archive"} {
		if err := revokeOtherAccess(filepath.Join(letsEncryptConfig, dir)); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(omniTLSRenewHook), 0o755); err != nil {
		return err
	}
	hook := "#!/bin/sh\n" +
		"# Installed by omni provision: the server holds a copy of the certificate\n" +
		"# taken at start (LoadCredential), so a renewal needs a restart.\n" +
		"exec systemctl try-restart omni.service\n"
	if err := writeFileMode(omniTLSRenewHook, []byte(hook), 0o700); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	// The certbot package ships its renewal timer disabled; without it the
	// certificate expires after 90 days and the hook above never fires.
	return run(ctx, "systemctl", "enable", "--now", "certbot-renew.timer")
}

// tlsCredentialDropIn is the omni.service drop-in that loads domain's
// certificate and key as the tls-cert and tls-key credentials, which
// omni.ini's TLS_CERT_FILE and TLS_KEY_FILE name.
func tlsCredentialDropIn(domain string) string {
	live := letsEncryptConfig + "/live/" + domain
	return "# Written by omni provision. The server reads its certificate as systemd\n" +
		"# credentials, so the key stays readable by root alone.\n" +
		"[Service]\n" +
		"LoadCredential=tls-cert:" + live + "/fullchain.pem\n" +
		"LoadCredential=tls-key:" + live + "/privkey.pem\n"
}

// writeFileMode writes data to path with exactly mode, whatever the umask.
func writeFileMode(path string, data []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// revokeOtherAccess clears the "other" permission bits on everything under
// root. A missing root is fine: there is nothing to expose.
func revokeOtherAccess(root string) error {
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil // live/ holds symlinks; their targets are walked under archive/
		}
		if mode := info.Mode().Perm(); mode&0o007 != 0 {
			return os.Chmod(path, mode&^0o007)
		}
		return nil
	})
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// convergePlugins fetches the full roster from the now-healthy server and
// drives each plugin to its desired state: runnable plugins install and
// start (pending ones register dark so the admin sees the announcement),
// the rest stop. Convergence stopping a disabled unit is a courtesy to
// reclaim RSS — the DB flip plus the server's dark registration is what
// makes disable true. It aggregates failures instead of aborting on the
// first: one plugin that will not install must not stop the others, and
// none of them fail the provisioner.
func convergePlugins(ctx context.Context, log *slog.Logger, serverURL string) error {
	roster, err := fetchFullPlugins(ctx, serverURL+"/plugins/desired?full=1")
	if err != nil {
		return fmt.Errorf("fetch roster: %w", err)
	}
	var failed []string
	for _, p := range roster {
		if !pluginShouldRun(p) {
			if err := stopIfActive(ctx, p.Unit); err != nil {
				log.Warn("plugin stop failed", "plugin", p.Name, "err", err)
				failed = append(failed, p.Name)
			}
			continue
		}
		if err := convergePlugin(ctx, p); err != nil {
			log.Warn("plugin converge failed", "plugin", p.Name, "err", err)
			failed = append(failed, p.Name)
			continue
		}
		log.Info("plugin converged", "plugin", p.Name, "unit", p.Unit)
	}
	if len(failed) > 0 {
		return fmt.Errorf("plugins not healthy: %s", strings.Join(failed, ", "))
	}
	return nil
}

// runConvergePlugins is `omni converge-plugins`: the install-free half of
// convergence — start enabled units, stop disabled ones — with no RPM
// download (no B2 session needed). Root runs it on demand: by hand, or via
// the omni-converge.path unit when the server drops the converge trigger
// after a page toggle. Same best-effort aggregation as convergePlugins.
func runConvergePlugins() {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	serverURL := localBase()
	if err := awaitHealthy(ctx, serverURL+"/metrics"); err != nil {
		log.Error("converge-plugins: server not healthy", "err", err)
		os.Exit(1)
	}
	roster, err := fetchFullPlugins(ctx, serverURL+"/plugins/desired?full=1")
	if err != nil {
		log.Error("converge-plugins: fetch roster", "err", err)
		os.Exit(1)
	}
	var failed []string
	for _, p := range roster {
		if !pluginShouldRun(p) {
			if err := stopIfActive(ctx, p.Unit); err != nil {
				log.Warn("plugin stop failed", "plugin", p.Name, "err", err)
				failed = append(failed, p.Name)
			}
			continue
		}
		if err := run(ctx, "systemctl", "start", p.Unit); err != nil {
			log.Warn("plugin start failed", "plugin", p.Name, "err", err)
			failed = append(failed, p.Name)
			continue
		}
		if err := waitActive(ctx, p.Unit, 30*time.Second); err != nil {
			log.Warn("plugin not active", "plugin", p.Name, "err", err)
			failed = append(failed, p.Name)
			continue
		}
		log.Info("plugin converged", "plugin", p.Name, "unit", p.Unit)
	}
	if len(failed) > 0 {
		log.Error("converge-plugins: plugins not healthy", "plugins", strings.Join(failed, ", "))
		os.Exit(1)
	}
	log.Info("converge-plugins complete")
}

// stopIfActive stops unit when it is running; a stopped unit is the
// common case (converge runs on every toggle) and stays silent.
func stopIfActive(ctx context.Context, unit string) error {
	if run(ctx, "systemctl", "is-active", "--quiet", unit) != nil {
		return nil
	}
	return run(ctx, "systemctl", "stop", unit)
}

// convergeTriggerPath is the file the server touches to ask for
// privileged convergence. omni-converge.path watches it and runs `omni
// converge-plugins` as root. /var/lib/omni is the server's writable state
// dir (see tmpfiles).
const convergeTriggerPath = "/var/lib/omni/converge-requested"

// requestConverge drops the converge trigger; best-effort always — a dev
// box has no path unit watching, and convergence must never fail a page
// toggle. Toggles are rare, so a warning (not silence) on failure.
func requestConverge(log *slog.Logger) {
	stamp := time.Now().UTC().Format(time.RFC3339) + "\n"
	if err := os.WriteFile(convergeTriggerPath, []byte(stamp), 0o644); err != nil {
		log.Warn("converge trigger not written", "err", err)
	}
}

// convergePlugin installs the desired RPM from the configured open dnf repo,
// then starts the unit. dnf install of a package name is idempotent, so this
// is safe on every re-run. A non-empty version pins to "<pkg>-<version>";
// empty tracks the repo's latest.
func convergePlugin(ctx context.Context, p pluginRow) error {
	pkg := p.Package
	if p.Version != "" {
		pkg = p.Package + "-" + p.Version
	}
	if err := run(ctx, "dnf", "install", "-y", pkg); err != nil {
		return fmt.Errorf("install %s: %w", pkg, err)
	}
	// `start`, not `enable --now`: plugin units are static (no [Install]), so
	// they never auto-start at boot behind the provisioner's back. Provision
	// starts them every run; a re-run is a no-op when the unit is already active.
	if err := run(ctx, "systemctl", "start", p.Unit); err != nil {
		return fmt.Errorf("start %s: %w", p.Unit, err)
	}
	// Liveness only for now: is the unit active? Real per-plugin SoH — is the
	// *work* healthy, not just the process breathing — lands when plugins begin
	// self-reporting to the DB; this is the seam where provision will read it.
	return waitActive(ctx, p.Unit, 30*time.Second)
}

// --- small process / IO / systemd helpers ---

func run(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func startUnit(ctx context.Context, unit string) error {
	return run(ctx, "systemctl", "start", unit)
}

func waitActive(ctx context.Context, unit string, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		if run(ctx, "systemctl", "is-active", "--quiet", unit) == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not become active within %s", unit, within)
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func awaitHealthy(ctx context.Context, url string) error {
	client := &http.Client{Timeout: 3 * time.Second}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no healthy response from %s", url)
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// fetchFullPlugins reads the whole roster including disabled rows (the
// ?full=1 form of /plugins/desired) for convergence decisions.
func fetchFullPlugins(ctx context.Context, url string) ([]pluginRow, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("roster endpoint returned %d", resp.StatusCode)
	}
	var out []pluginRow
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// sdNotify sends a datagram to systemd's notify socket. A no-op when the process
// was not started with Type=notify (e.g. a hand-run `omni provision` in a
// shell), so it is always safe to call.
func sdNotify(state string) {
	sock := platform.NotifySocket()
	if sock == "" {
		return
	}
	name := sock
	if strings.HasPrefix(name, "@") { // abstract namespace socket
		name = "\x00" + name[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(state + "\n"))
}

type kv struct{ dst, src string }

// writeEnvFile renders KEY=value lines for a scoped service env file, mapping
// Doppler source names to the destination names the service expects. A missing
// source secret is fatal — a half-populated env file fails later and more
// obscurely than failing here.
func writeEnvFile(path string, mode os.FileMode, secrets map[string]string, keys []kv) error {
	var b strings.Builder
	for _, k := range keys {
		v, ok := secrets[k.src]
		if !ok {
			return fatal("secret %q (needed as %s in %s) missing from Doppler", k.src, k.dst, path)
		}
		fmt.Fprintf(&b, "%s=%s\n", k.dst, v)
	}
	if err := os.WriteFile(path, []byte(b.String()), mode); err != nil {
		return err
	}
	return os.Chmod(path, mode) // WriteFile honours umask; enforce the exact bits
}

// writeEnvFileOptional renders KEY=value lines like writeEnvFile but SKIPS
// source secrets absent from the secret manager instead of failing. Plugin
// secrets are optional: a missing one means that plugin registers
// needs-configuration by design, never a failed provision. The file is always
// written (possibly empty) so a unit's EnvironmentFile=- reference stays valid.
func writeEnvFileOptional(path string, mode os.FileMode, secrets map[string]string, keys []kv) error {
	var b strings.Builder
	for _, k := range keys {
		v, ok := secrets[k.src]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "%s=%s\n", k.dst, v)
	}
	if err := os.WriteFile(path, []byte(b.String()), mode); err != nil {
		return err
	}
	return os.Chmod(path, mode) // WriteFile honours umask; enforce the exact bits
}

// appendEnvKeysOptional appends KEY=value lines for source secrets present in
// the secret manager to an already-rendered env file, leaving it untouched
// when none are present. Used for optional keys that belong in a file whose
// required keys were written with writeEnvFile.
func appendEnvKeysOptional(path string, mode os.FileMode, secrets map[string]string, keys []kv) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, k := range keys {
		v, ok := secrets[k.src]
		if !ok {
			continue
		}
		if _, err := fmt.Fprintf(f, "%s=%s\n", k.dst, v); err != nil {
			return err
		}
	}
	return os.Chmod(path, mode)
}

func parseEnv(s string) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		m[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return m
}

// localBase is this box's own server, on the PORT its ini configures.
func localBase() string {
	return "http://127.0.0.1:" + loadServerConfig().Port
}
