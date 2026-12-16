package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// `omni deploy <domain>` turns a bare EL10 box that has the omni RPM
// installed into a running, public omni server. It is the one deploy path:
// by hand as root, or from cloud-init user data. Every step is safe to run
// again after a partial failure.
//
// The steps run in a fixed order and the cloud metadata guard (step 4) comes
// before anything that starts an omni service or a plugin: on DigitalOcean the
// user data that carries the Doppler token is readable at 169.254.169.254 by
// any local process, so no plugin may start before that address is closed to
// every user but root.

// deployGuardUnit is the systemd unit that closes the cloud metadata address
// to every user but root (packaging/omni-metadata-guard.service).
const (
	deployGuardUnit  = "omni-metadata-guard.service"
	deployGuardTable = "omni_metadata_guard"
)

// Paths deploy reads and writes. They are fields of deployPaths so tests can
// point them at a temp dir.
type deployPaths struct {
	token      string // /etc/omni/doppler.token
	ini        string // /etc/omni/omni.ini
	marker     string // /etc/omni/deployed-domain
	backupIni  string // /etc/omni/backup.ini
	automatic  string // /etc/dnf/automatic.conf
	omniConfig string // /etc/omni
}

func liveDeployPaths() deployPaths {
	return deployPaths{
		token:      dopplerTokenPath,
		ini:        "/etc/omni/omni.ini",
		marker:     "/etc/omni/deployed-domain",
		backupIni:  backupIniPath,
		automatic:  "/etc/dnf/automatic.conf",
		omniConfig: "/etc/omni",
	}
}

// deployDeps is the seam deploy runs through: files, subprocesses, the secret
// prompt, Doppler, DigitalOcean, and the final HTTPS check. Production passes
// liveDeployDeps; tests pass fakes, so every branch runs without a box.
type deployDeps struct {
	out   io.Writer
	paths deployPaths

	euid      func() int
	readFile  func(string) ([]byte, error)
	writeFile func(path string, data []byte, mode os.FileMode) error // makes parent dirs, sets exactly mode
	run       func(ctx context.Context, name string, args ...string) error

	// promptSecret reads one line with the terminal echo off.
	promptSecret func(prompt string) (string, error)
	// fetchSecrets downloads the Doppler config the token reads.
	fetchSecrets func(ctx context.Context, token string) (map[string]string, error)
	// scopeBackupIni is ensureBackupIni.
	scopeBackupIni func(domain string) error
	// publicIP is this box's public IPv4 address.
	publicIP func(ctx context.Context) (string, error)
	// dns talks to the DigitalOcean API.
	dns dnsClient
	// b2 talks to the Backblaze API.
	b2 b2Client
	// checkHTTPS asks https://<domain>/metrics of this box, verifying the
	// certificate for domain whatever DNS says.
	checkHTTPS func(ctx context.Context, domain string) error
}

// deployStepError names the step that failed so the operator sees where.
type deployStepError struct {
	n    int
	name string
	err  error
}

func (e *deployStepError) Error() string {
	return fmt.Sprintf("step %d (%s) failed: %v", e.n, e.name, e.err)
}
func (e *deployStepError) Unwrap() error { return e.err }

// errDeployUsage marks a command-line mistake: exit status 2, usage printed.
var errDeployUsage = errors.New("usage: omni deploy <domain>")

// runDeploy is the `omni deploy` subcommand.
func runDeploy(args []string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 40*time.Minute)
	defer cancel()

	deps := liveDeployDeps()
	err := runDeployWith(ctx, deps, args)
	if err == nil {
		return
	}
	var ue *deployUsageError
	if errors.As(err, &ue) {
		fmt.Fprintf(os.Stderr, "omni deploy: %v\n", ue.err)
		fmt.Fprintln(os.Stderr, "usage: omni deploy <domain>   (for example: omni deploy omni-test.codega.io)")
		os.Exit(2)
	}
	fmt.Fprintf(os.Stderr, "\nomni deploy: %v\n", err)
	var se *deployStepError
	if errors.As(err, &se) && se.n >= 9 {
		fmt.Fprintln(os.Stderr, "see what the provisioner did:  journalctl -u omni-provision --no-pager | tail -n 60")
	}
	fmt.Fprintln(os.Stderr, "Fix the problem and run the same command again; every step is safe to repeat.")
	os.Exit(1)
}

// deployUsageError is a bad command line.
type deployUsageError struct{ err error }

func (e *deployUsageError) Error() string { return e.err.Error() }
func (e *deployUsageError) Unwrap() error { return e.err }

func usageErr(format string, a ...any) error {
	return &deployUsageError{fmt.Errorf(format, a...)}
}

// runDeployWith runs the whole deploy through deps.
func runDeployWith(ctx context.Context, d deployDeps, args []string) error {
	const total = 11
	say := func(n int, format string, a ...any) {
		fmt.Fprintf(d.out, "[%d/%d] %s\n", n, total, fmt.Sprintf(format, a...))
	}
	fail := func(n int, name string, err error) error { return &deployStepError{n, name, err} }

	// 1. Arguments and privilege.
	if len(args) != 1 {
		return usageErr("expected exactly one argument, the domain; got %d", len(args))
	}
	domain := args[0]
	if err := validateDeployDomain(domain); err != nil {
		return usageErr("%v", err)
	}
	if d.euid() != 0 {
		return fail(1, "root", errors.New("omni deploy must run as root (try: sudo omni deploy "+domain+")"))
	}
	say(1, "deploying %s", domain)

	// 2. One domain per box.
	previous, err := deployedDomain(d)
	if err != nil {
		return fail(2, "domain check", err)
	}
	if previous != "" && previous != domain {
		return fail(2, "domain check", fmt.Errorf(
			"this box is already deployed as %s. A box serves one domain, because the domain scopes its backups; "+
				"deploy %s on a fresh box instead", previous, domain))
	}
	say(2, "domain %s is new to this box or unchanged", domain)

	// 3. The Doppler token.
	token, fromPrompt, err := obtainDopplerToken(d)
	if err != nil {
		return fail(3, "doppler token", err)
	}
	if fromPrompt {
		say(3, "Doppler token saved to %s (mode 0600)", d.paths.token)
	} else {
		say(3, "using the Doppler token in %s", d.paths.token)
	}

	// 4. Close the cloud metadata address before anything else starts.
	if err := d.run(ctx, "systemctl", "enable", "--now", deployGuardUnit); err != nil {
		return fail(4, "metadata guard", fmt.Errorf("could not start %s, so the Doppler token in cloud user data is not protected: %w", deployGuardUnit, err))
	}
	if err := d.run(ctx, "nft", "list", "table", "inet", deployGuardTable); err != nil {
		return fail(4, "metadata guard", fmt.Errorf("the nftables table %s is not loaded: %w", deployGuardTable, err))
	}
	say(4, "169.254.169.254 is closed to every user but root")

	// 5. Secrets: all the missing names in one message.
	secrets, err := d.fetchSecrets(ctx, token)
	if err != nil {
		return fail(5, "doppler secrets", redactSecret(err, token))
	}
	if msg := deploySecretsProblem(secrets); msg != "" {
		return fail(5, "doppler secrets", errors.New(msg))
	}
	buckets, err := checkBackblazeKeys(ctx, d.b2, secrets)
	if err != nil {
		return fail(5, "backblaze keys", err)
	}
	say(5, "Doppler has every required secret; Backblaze keys are valid (files bucket %s in %s, backup bucket %s)",
		buckets.files.BucketName, buckets.files.Region, buckets.backup.BucketName)

	// 6. Configuration.
	if err := d.writeFile(d.paths.marker, []byte(domain+"\n"), 0o644); err != nil {
		return fail(6, "config", fmt.Errorf("write %s: %w", d.paths.marker, err))
	}
	googleID, err := configureOmniIni(d, domain, secrets, [][2]string{
		{"B2_BUCKET", buckets.files.BucketName},
		{"B2_REGION", buckets.files.Region},
	})
	if err != nil {
		return fail(6, "config", err)
	}
	if err := d.scopeBackupIni(domain); err != nil {
		return fail(6, "config", fmt.Errorf("scope backup.ini: %w", err))
	}
	if err := setBackupBucket(d, buckets.backup.BucketName); err != nil {
		return fail(6, "config", err)
	}
	if err := verifyBackupScoped(d, domain); err != nil {
		return fail(6, "config", err)
	}
	say(6, "%s and backup.ini are set for %s", d.paths.ini, domain)

	// 7. DNS.
	ip, err := d.publicIP(ctx)
	if err != nil {
		return fail(7, "dns", err)
	}
	created, err := d.dns.ensureARecord(ctx, secrets["DO_API_TOKEN"], domain, ip)
	if err != nil {
		return fail(7, "dns", redactSecret(err, secrets["DO_API_TOKEN"]))
	}
	if created {
		say(7, "created the DNS record %s -> %s", domain, ip)
	} else {
		say(7, "DNS already has %s -> %s", domain, ip)
	}

	// 8. Firewall and automatic security updates.
	if err := deployFirewall(ctx, d); err != nil {
		return fail(8, "firewall", err)
	}
	say(8, "firewalld allows http and https; automatic security updates are on")

	// 9. Start the stack and wait for it.
	for _, c := range [][]string{
		{"systemctl", "daemon-reload"},
		{"systemctl", "enable", "omni.target"},
		// restart, not start: the unit is RemainAfterExit, so a rerun must
		// really run again. Type=notify makes this wait for the server.
		{"systemctl", "restart", "omni-provision.service"},
	} {
		if err := d.run(ctx, c[0], c[1:]...); err != nil {
			return fail(9, "start", err)
		}
	}
	say(9, "the server is up (plugins keep installing in the background)")

	// 10. HTTPS, verified for the domain, before DNS has to have spread.
	if err := d.checkHTTPS(ctx, domain); err != nil {
		return fail(10, "https check", err)
	}
	say(10, "https://%s/metrics answers with a valid certificate", domain)

	// 11. What to do next.
	say(11, "done")
	printDeployNextSteps(d.out, domain, googleID != "")
	return nil
}

// domainPattern is a lower-case hostname with at least one dot whose last
// label starts with a letter (so an IP address never matches).
var domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validateDeployDomain accepts a lower-case hostname with a dot and nothing
// else: no scheme, path, port, upper case, or flag.
func validateDeployDomain(domain string) error {
	if strings.HasPrefix(domain, "-") {
		return fmt.Errorf("%q looks like a flag; omni deploy takes no options", domain)
	}
	if strings.Contains(domain, "://") || strings.ContainsAny(domain, "/:?#@ ") {
		return fmt.Errorf("%q must be a bare host name such as omni-test.codega.io, with no scheme, port or path", domain)
	}
	if domain != strings.ToLower(domain) {
		return fmt.Errorf("%q must be lower case", domain)
	}
	if len(domain) > 253 || !domainPattern.MatchString(domain) {
		return fmt.Errorf("%q is not a host name with a dot, such as omni-test.codega.io", domain)
	}
	return nil
}

// deployedDomain is the domain this box was already deployed under: the
// marker file, or else a non-default OAUTH_REDIRECT_BASE already in omni.ini.
// "" means the box has not been deployed.
func deployedDomain(d deployDeps) (string, error) {
	raw, err := d.readFile(d.paths.marker)
	switch {
	case err == nil:
		if v := strings.TrimSpace(string(raw)); v != "" {
			return v, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("read %s: %w", d.paths.marker, err)
	}
	ini, err := d.readFile(d.paths.ini)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read %s: %w", d.paths.ini, err)
	}
	if base, ok := iniValue(string(ini), "OAUTH_REDIRECT_BASE"); ok {
		if u, err := url.Parse(base); err == nil && u.Hostname() != "" && u.Hostname() != "codega.io" {
			return u.Hostname(), nil
		}
	}
	return "", nil
}

// obtainDopplerToken returns the token from the token file, or reads it from
// the terminal (echo off) and saves it root-only. The token is never printed,
// logged, or passed in argv.
func obtainDopplerToken(d deployDeps) (token string, prompted bool, err error) {
	raw, err := d.readFile(d.paths.token)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, fmt.Errorf("read %s: %w", d.paths.token, err)
	}
	if tok := strings.TrimSpace(string(raw)); tok != "" {
		// Make sure a token someone else wrote is not world-readable.
		if err := d.writeFile(d.paths.token, []byte(tok+"\n"), 0o600); err != nil {
			return "", false, fmt.Errorf("secure %s: %w", d.paths.token, err)
		}
		return tok, false, nil
	}
	tok, err := d.promptSecret("Doppler service token (input hidden): ")
	if err != nil {
		return "", false, fmt.Errorf("no token in %s and none could be read from the terminal (%v); write the token to that file (mode 0600) and run again", d.paths.token, err)
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", false, fmt.Errorf("no token given; write it to %s (mode 0600) and run again", d.paths.token)
	}
	if err := d.writeFile(d.paths.token, []byte(tok+"\n"), 0o600); err != nil {
		return "", false, fmt.Errorf("save %s: %w", d.paths.token, err)
	}
	return tok, true, nil
}

// deployRequiredSecrets are the Doppler names a deploy cannot do without:
// what provision renders into its files, the DigitalOcean token for DNS and
// TLS, and the key that seals the server's own secrets.
var deployRequiredSecrets = []string{
	"DO_API_TOKEN",
	"B2_FILES_KEY_ID",
	"B2_FILES_APP_KEY",
	"B2_BACKUP_KEY_ID",
	"B2_BACKUP_APP_KEY",
	"GOOGLE_OAUTH_CLIENT_SECRET",
	"SERVER_SECRETS_KEY",
}

// deploySecretsProblem is "" when secrets holds every required name, else one
// message naming all that are missing (or malformed).
func deploySecretsProblem(secrets map[string]string) string {
	var missing []string
	for _, name := range deployRequiredSecrets {
		if strings.TrimSpace(secrets[name]) == "" {
			missing = append(missing, name)
		}
	}
	badKey := false
	if v := strings.TrimSpace(secrets["SERVER_SECRETS_KEY"]); v != "" {
		if _, err := serverSecretsKey(v); err != nil {
			badKey = true
		}
	}
	if len(missing) == 0 && !badKey {
		return ""
	}
	var b strings.Builder
	if len(missing) > 0 {
		fmt.Fprintf(&b, "Doppler is missing %d required secret(s): %s.\n", len(missing), strings.Join(missing, ", "))
	}
	if badKey {
		b.WriteString("SERVER_SECRETS_KEY is set but is not 32 random bytes in base64.\n")
	}
	if badKey || hasString(missing, "SERVER_SECRETS_KEY") {
		b.WriteString("SERVER_SECRETS_KEY is 32 random bytes, base64: create it with `openssl rand -base64 32`. " +
			"Keep it only in Doppler, never beside the backups. Losing it means a restored server will not start.\n")
	}
	b.WriteString("Add them to the Doppler config this token reads, then run the same command again.")
	return b.String()
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// redactSecret removes secret from an error's text, so a tool that echoes its
// input cannot put the token on the screen.
func redactSecret(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "[redacted]"))
}

// configureOmniIni points omni.ini at domain and, when Doppler carries it,
// writes the public Google client id. It returns the client id now in effect.
func configureOmniIni(d deployDeps, domain string, secrets map[string]string, extra [][2]string) (googleID string, err error) {
	raw, err := d.readFile(d.paths.ini)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", d.paths.ini, err)
	}
	pairs := [][2]string{
		{"OAUTH_REDIRECT_BASE", "https://" + domain},
		{"OAUTH_ALLOWED_REDIRECTS", "https://" + domain + "/"},
	}
	pairs = append(pairs, extra...)
	if id := strings.TrimSpace(secrets["GOOGLE_OAUTH_CLIENT_ID"]); id != "" {
		pairs = append(pairs, [2]string{"GOOGLE_OAUTH_CLIENT_ID", id})
	}
	updated := setIniValues(string(raw), pairs)
	if updated != string(raw) {
		if err := d.writeFile(d.paths.ini, []byte(updated), 0o644); err != nil {
			return "", fmt.Errorf("write %s: %w", d.paths.ini, err)
		}
	}
	id, _ := iniValue(updated, "GOOGLE_OAUTH_CLIENT_ID")
	return strings.TrimSpace(id), nil
}

// iniActiveKey returns the key of an active "KEY = value" line.
func iniActiveKey(line string) (key, value string, ok bool) {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
		return "", "", false
	}
	k, v, found := strings.Cut(t, "=")
	if !found {
		return "", "", false
	}
	return strings.TrimSpace(k), strings.TrimSpace(v), true
}

// iniValue is the value of the first active line for key.
func iniValue(ini, key string) (string, bool) {
	for _, line := range strings.Split(ini, "\n") {
		if k, v, ok := iniActiveKey(line); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// setIniValues sets each key in ini: an active line is rewritten in place
// (a repeated one is dropped), a missing key is appended. Comments and every
// other line stay exactly as they were, so it is idempotent.
func setIniValues(ini string, pairs [][2]string) string {
	lines := strings.Split(ini, "\n")
	for _, p := range pairs {
		key, val := p[0], p[1]
		want := key + " = " + val
		seen := false
		out := lines[:0:0]
		for _, line := range lines {
			if k, _, ok := iniActiveKey(line); ok && k == key {
				if seen {
					continue
				}
				seen = true
				if strings.TrimSpace(line) == want {
					out = append(out, line)
				} else {
					out = append(out, want)
				}
				continue
			}
			out = append(out, line)
		}
		lines = out
		if !seen {
			// Keep the file's trailing newline as the last element.
			if n := len(lines); n > 0 && lines[n-1] == "" {
				lines = append(lines[:n-1], want, "")
			} else {
				lines = append(lines, want, "")
			}
		}
	}
	return strings.Join(lines, "\n")
}

// setBackupBucket writes B2_BACKUP_BUCKET into backup.ini.
func setBackupBucket(d deployDeps, bucket string) error {
	raw, err := d.readFile(d.paths.backupIni)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s is missing; install omni-backup (dnf install omni-backup)", d.paths.backupIni)
		}
		return fmt.Errorf("read %s: %w", d.paths.backupIni, err)
	}
	updated := setIniValues(string(raw), [][2]string{{"B2_BACKUP_BUCKET", bucket}})
	if updated == string(raw) {
		return nil
	}
	if err := d.writeFile(d.paths.backupIni, []byte(updated), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", d.paths.backupIni, err)
	}
	return nil
}

// verifyBackupScoped fails when backup.ini still has the shared, unscoped
// prefix: two boxes on one prefix would overwrite each other's backups.
func verifyBackupScoped(d deployDeps, domain string) error {
	raw, err := d.readFile(d.paths.backupIni)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s is missing; install omni-backup (dnf install omni-backup)", d.paths.backupIni)
		}
		return fmt.Errorf("read %s: %w", d.paths.backupIni, err)
	}
	for _, key := range []string{"B2_PREFIX", "B2_BACKUP_PREFIX"} {
		if v, ok := iniValue(string(raw), key); ok && v == "backups" {
			return fmt.Errorf("%s still has %s = backups; it must be backups/%s so this box does not share a backup folder", d.paths.backupIni, key, domain)
		}
	}
	return nil
}

// automaticConf keeps the box on automatic security updates.
const automaticConf = `[commands]
upgrade_type = security
apply_updates = yes
download_updates = yes
[emitters]
emit_via = stdio
[base]
debuglevel = 1
`

// deployFirewall enables firewalld with http and https allowed (ssh stays as
// it is) and turns on automatic security updates.
func deployFirewall(ctx context.Context, d deployDeps) error {
	cmds := [][]string{
		{"systemctl", "enable", "--now", "firewalld"},
		{"firewall-cmd", "--permanent", "--add-service=http"},
		{"firewall-cmd", "--permanent", "--add-service=https"},
		{"firewall-cmd", "--reload"},
	}
	for _, c := range cmds {
		if err := d.run(ctx, c[0], c[1:]...); err != nil {
			return err
		}
	}
	cur, err := d.readFile(d.paths.automatic)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if string(cur) != automaticConf {
		if err := d.writeFile(d.paths.automatic, []byte(automaticConf), 0o644); err != nil {
			return err
		}
	}
	return d.run(ctx, "systemctl", "enable", "--now", "dnf-automatic-install.timer")
}

// printDeployNextSteps tells the operator how to sign in. The commands come
// from the real flags of `signup-rule add` and `admin grant`.
func printDeployNextSteps(w io.Writer, domain string, haveGoogleID bool) {
	fmt.Fprintf(w, `
omni is running at https://%[1]s

Next:

1. Register this redirect URI with your Google OAuth client
   (Google Cloud console > APIs & Services > Credentials):

       https://%[1]s%[2]s
`, domain, googleCallbackPath)
	if !haveGoogleID {
		fmt.Fprintf(w, `
   Doppler has no GOOGLE_OAUTH_CLIENT_ID and omni.ini has none, so nobody can
   sign in yet. Set GOOGLE_OAUTH_CLIENT_ID = <your client id> in
   /etc/omni/omni.ini, then run: systemctl restart omni.service
`)
	}
	fmt.Fprintf(w, `
2. Become the administrator (use the address you will sign in with):

       runuser -u omni-app -- /usr/bin/omni admin grant --email you@example.com

3. Optional, let other people sign up (every verified address at a domain):

       runuser -u omni-app -- /usr/bin/omni signup-rule add --domain example.com --effect allow

4. MCP clients connect to:

       https://%[1]s/mcp

Plugins are still being installed in the background; watch them with:
       journalctl -fu omni-provision
`, domain)
}

// googleCallbackPath is where the server mounts the Google sign-in callback
// (newOIDCHandler registers redirectBase + this path with Google).
const googleCallbackPath = "/auth/google/callback"

// --- DigitalOcean DNS ---

// dnsClient is a minimal DigitalOcean API client: zones and records, plain
// net/http. base is injectable for tests.
type dnsClient struct {
	base string // https://api.digitalocean.com
	hc   *http.Client
}

const doAPIBase = "https://api.digitalocean.com"

type doDomain struct {
	Name string `json:"name"`
}

type doRecord struct {
	ID   int    `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
}

// call makes one API request and decodes the JSON answer into out.
func (c dnsClient) call(ctx context.Context, method, token, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.base, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("DigitalOcean API: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(data))
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &e) == nil && e.Message != "" {
			msg = e.Message
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("DigitalOcean rejected DO_API_TOKEN (HTTP 401): %s", msg)
		}
		return fmt.Errorf("DigitalOcean API %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

const doPageSize = 200

// zones lists every DNS zone in the account.
func (c dnsClient) zones(ctx context.Context, token string) ([]string, error) {
	var all []string
	for page := 1; ; page++ {
		var r struct {
			Domains []doDomain `json:"domains"`
		}
		if err := c.call(ctx, http.MethodGet, token, fmt.Sprintf("/v2/domains?per_page=%d&page=%d", doPageSize, page), nil, &r); err != nil {
			return nil, err
		}
		for _, z := range r.Domains {
			all = append(all, z.Name)
		}
		if len(r.Domains) < doPageSize {
			return all, nil
		}
	}
}

// records lists the records of zone whose full name is fqdn.
func (c dnsClient) records(ctx context.Context, token, zone, fqdn string) ([]doRecord, error) {
	var all []doRecord
	for page := 1; ; page++ {
		var r struct {
			Records []doRecord `json:"domain_records"`
		}
		path := fmt.Sprintf("/v2/domains/%s/records?name=%s&per_page=%d&page=%d",
			url.PathEscape(zone), url.QueryEscape(fqdn), doPageSize, page)
		if err := c.call(ctx, http.MethodGet, token, path, nil, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Records...)
		if len(r.Records) < doPageSize {
			return all, nil
		}
	}
}

// zoneFor is the longest zone that is domain itself or a parent of it.
func zoneFor(zones []string, domain string) string {
	best := ""
	for _, z := range zones {
		z = strings.ToLower(strings.TrimSuffix(z, "."))
		if (domain == z || strings.HasSuffix(domain, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

// ensureARecord makes domain resolve to ip. It reports whether it created
// the record. It never changes or deletes a record: an A, AAAA or CNAME for
// the name that points anywhere else is refused, because that name may be a
// live server that shares this domain's backup folder.
func (c dnsClient) ensureARecord(ctx context.Context, token, domain, ip string) (created bool, err error) {
	if token == "" {
		return false, errors.New("DO_API_TOKEN is empty")
	}
	zones, err := c.zones(ctx, token)
	if err != nil {
		return false, err
	}
	zone := zoneFor(zones, domain)
	if zone == "" {
		return false, fmt.Errorf("no DNS zone in this DigitalOcean account covers %s; add its parent domain under Networking > Domains first", domain)
	}
	name := "@"
	if domain != zone {
		name = strings.TrimSuffix(domain, "."+zone)
	}
	recs, err := c.records(ctx, token, zone, domain)
	if err != nil {
		return false, err
	}
	match := false
	for _, r := range recs {
		if r.Name != name {
			continue
		}
		switch r.Type {
		case "A":
			if r.Data == ip {
				match = true
				continue
			}
		case "AAAA", "CNAME":
		default:
			continue
		}
		return false, fmt.Errorf("%s already has a %s record pointing to %s, not to this server (%s). "+
			"Not changing it: it may be a live server that shares this backup folder. "+
			"Choose another domain, or remove that record yourself if you are sure", domain, r.Type, r.Data, ip)
	}
	if match {
		return false, nil
	}
	rec := map[string]any{"type": "A", "name": name, "data": ip, "ttl": 300}
	if err := c.call(ctx, http.MethodPost, token, "/v2/domains/"+url.PathEscape(zone)+"/records", rec, nil); err != nil {
		return false, err
	}
	return true, nil
}

// --- Backblaze keys ---

const b2APIBase = "https://api.backblazeb2.com"

// b2Client calls the Backblaze B2 native API; base is injectable for tests.
type b2Client struct {
	base string
	hc   *http.Client
}

// b2Key is what b2_authorize_account says about one application key.
type b2Key struct {
	BucketName   string   // the one bucket the key is limited to, "" if unlimited
	Capabilities []string // what the key may do
	Region       string   // from the S3 endpoint, such as us-west-004
}

// authorize asks Backblaze what the key pair is. It reports a rejected key as
// such and never includes the key values in an error.
func (c b2Client) authorize(ctx context.Context, keyID, appKey string) (b2Key, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.base, "/")+"/b2api/v2/b2_authorize_account", nil)
	if err != nil {
		return b2Key{}, err
	}
	req.SetBasicAuth(keyID, appKey)
	resp, err := c.hc.Do(req)
	if err != nil {
		return b2Key{}, fmt.Errorf("Backblaze API: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		msg := strings.TrimSpace(e.Code + " " + e.Message)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return b2Key{}, fmt.Errorf("Backblaze answered HTTP %d: %s", resp.StatusCode, msg)
	}
	var out struct {
		S3APIURL string `json:"s3ApiUrl"`
		Allowed  struct {
			BucketName   *string  `json:"bucketName"`
			Capabilities []string `json:"capabilities"`
		} `json:"allowed"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return b2Key{}, fmt.Errorf("Backblaze answer is not JSON: %w", err)
	}
	k := b2Key{Capabilities: out.Allowed.Capabilities}
	if out.Allowed.BucketName != nil {
		k.BucketName = *out.Allowed.BucketName
	}
	u, err := url.Parse(out.S3APIURL)
	host := ""
	if err == nil {
		host = u.Hostname()
	}
	if rest, ok := strings.CutPrefix(host, "s3."); ok {
		k.Region = strings.TrimSuffix(rest, ".backblazeb2.com")
	}
	if k.Region == "" || strings.Contains(k.Region, ".") {
		return b2Key{}, fmt.Errorf("Backblaze gave no usable S3 endpoint (%q)", out.S3APIURL)
	}
	return k, nil
}

// b2RequiredCapabilities are what the server needs from a bucket key.
var b2RequiredCapabilities = []string{"listBuckets", "listFiles", "readFiles", "writeFiles", "deleteFiles"}

type deployBuckets struct{ files, backup b2Key }

// checkBackblazeKeys proves each key pair works, is limited to exactly one
// bucket, may do everything the server needs there, and that the two pairs
// are for two buckets. The error names the Doppler secrets at fault.
func checkBackblazeKeys(ctx context.Context, c b2Client, secrets map[string]string) (deployBuckets, error) {
	check := func(idName, keyName string) (b2Key, error) {
		k, err := c.authorize(ctx, strings.TrimSpace(secrets[idName]), strings.TrimSpace(secrets[keyName]))
		if err != nil {
			return b2Key{}, fmt.Errorf("%s / %s: %w. Create the application key again in Backblaze and update both Doppler secrets", idName, keyName, err)
		}
		if k.BucketName == "" {
			return b2Key{}, fmt.Errorf("%s / %s: the key is not limited to one bucket. Create an application key restricted to a single bucket", idName, keyName)
		}
		var lacking []string
		for _, want := range b2RequiredCapabilities {
			if !hasString(k.Capabilities, want) {
				lacking = append(lacking, want)
			}
		}
		if len(lacking) > 0 {
			return b2Key{}, fmt.Errorf("%s / %s: the key for bucket %s lacks %s. Create it with read and write access", idName, keyName, k.BucketName, strings.Join(lacking, ", "))
		}
		return k, nil
	}
	files, err := check("B2_FILES_KEY_ID", "B2_FILES_APP_KEY")
	if err != nil {
		return deployBuckets{}, err
	}
	backup, err := check("B2_BACKUP_KEY_ID", "B2_BACKUP_APP_KEY")
	if err != nil {
		return deployBuckets{}, err
	}
	if files.BucketName == backup.BucketName {
		return deployBuckets{}, fmt.Errorf("B2_FILES_* and B2_BACKUP_* keys are both for bucket %s; files and backups need a bucket each", files.BucketName)
	}
	return deployBuckets{files: files, backup: backup}, nil
}

// --- public IP ---

const doMetadataIPv4 = "http://169.254.169.254/metadata/v1/interfaces/public/0/ipv4/address"

// isPublicIPv4 reports whether s is a globally routable IPv4 address.
func isPublicIPv4(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil || ip.To4() == nil {
		return false
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if v := ip.To4(); v[0] == 100 && v[1]&0xc0 == 0x40 { // 100.64.0.0/10 carrier NAT
		return false
	}
	return true
}

// detectPublicIP is the DO metadata address, else the outbound interface
// address when that is public.
func detectPublicIP(ctx context.Context, metadata func(context.Context) (string, error), outbound func() (string, error)) (string, error) {
	if ip, err := metadata(ctx); err == nil && isPublicIPv4(ip) {
		return strings.TrimSpace(ip), nil
	}
	if ip, err := outbound(); err == nil && isPublicIPv4(ip) {
		return strings.TrimSpace(ip), nil
	}
	return "", errors.New("could not find this server's public IPv4 address: the DigitalOcean metadata service did not give one " +
		"and the outbound interface address is private. Deploy on a server with a public IPv4 address")
}

func liveMetadataIPv4(url string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return "", err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("metadata service: HTTP %d", resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
		return strings.TrimSpace(string(b)), err
	}
}

// liveOutboundIPv4 is the address the kernel would use to reach the internet.
// A UDP "connect" sends no packet.
func liveOutboundIPv4() (string, error) {
	c, err := net.Dial("udp4", "198.51.100.1:9")
	if err != nil {
		return "", err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

// --- HTTPS check ---

// checkHTTPSAt GETs https://<domain>/metrics by connecting to addr but
// verifying the certificate for domain against tlsCfg (its RootCAs, else the system pool), so
// it works before DNS has spread. It retries for up to a minute while the
// listener comes up.
func checkHTTPSAt(ctx context.Context, domain, addr string, tlsCfg *tls.Config, within time.Duration) error {
	cfg := tlsCfg.Clone()
	cfg.ServerName = domain
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: cfg,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
			},
		},
	}
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(within)
	var last error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+domain+"/metrics", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			last = fmt.Errorf("https://%s/metrics answered HTTP %d", domain, resp.StatusCode)
		} else {
			last = fmt.Errorf("https://%s/metrics (via %s): %w", domain, addr, err)
		}
		if time.Now().After(deadline) {
			return last
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// --- live wiring ---

func liveDeployDeps() deployDeps {
	paths := liveDeployPaths()
	return deployDeps{
		out:      os.Stdout,
		paths:    paths,
		euid:     os.Geteuid,
		readFile: os.ReadFile,
		writeFile: func(path string, data []byte, mode os.FileMode) error {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			return writeFileMode(path, data, mode)
		},
		run:            run,
		promptSecret:   promptHidden,
		fetchSecrets:   fetchDopplerSecrets,
		scopeBackupIni: ensureBackupIni,
		publicIP: func(ctx context.Context) (string, error) {
			return detectPublicIP(ctx, liveMetadataIPv4(doMetadataIPv4), liveOutboundIPv4)
		},
		dns: dnsClient{base: doAPIBase, hc: &http.Client{Timeout: 20 * time.Second}},
		b2:  b2Client{base: b2APIBase, hc: &http.Client{Timeout: 20 * time.Second}},
		checkHTTPS: func(ctx context.Context, domain string) error {
			return checkHTTPSAt(ctx, domain, "127.0.0.1:443", &tls.Config{MinVersion: tls.VersionTLS12}, time.Minute)
		},
	}
}

// fetchDopplerSecrets downloads the Doppler config the token reads, with the
// same child-environment-only token hand-off provision uses.
func fetchDopplerSecrets(ctx context.Context, token string) (map[string]string, error) {
	if _, err := exec.LookPath("doppler"); err != nil {
		return nil, errors.New("the doppler command is not installed (dnf install doppler)")
	}
	cmd := dopplerDownloadCmd(ctx, token)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("doppler secrets download failed (is the token valid and scoped to one config?): %v: %s", err, msg)
	}
	return parseEnv(string(out)), nil
}

// promptHidden reads one line from the terminal with echo off (stty), and
// refuses when stdin is not a terminal.
func promptHidden(prompt string) (string, error) {
	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return "", errors.New("stdin is not a terminal")
	}
	off := exec.Command("stty", "-echo")
	off.Stdin = os.Stdin
	if err := off.Run(); err != nil {
		return "", fmt.Errorf("cannot turn terminal echo off: %w", err)
	}
	defer func() {
		on := exec.Command("stty", "echo")
		on.Stdin = os.Stdin
		_ = on.Run()
		fmt.Fprintln(os.Stderr)
	}()
	fmt.Fprint(os.Stderr, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return line, nil
}
