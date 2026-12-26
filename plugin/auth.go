package plugin

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"example.com/omni/internal/pluginproto"
	"example.com/omni/platform"
)

// bootstrapInitialBackoff is the first wait between bootstrap attempts;
// it doubles per attempt up to bootstrapMaxBackoff. Vars, not consts, so
// tests can shrink them (same pattern as heartbeatInterval in rpc.go).
var bootstrapInitialBackoff = 2 * time.Second

// bootstrapMaxBackoff caps the exponential backoff between bootstrap attempts.
var bootstrapMaxBackoff = 15 * time.Second

// bootstrapTimeout bounds Bootstrap's retry loop so a plugin main needs no
// change: two minutes covers a slow server restart without waiting forever.
var bootstrapTimeout = 2 * time.Minute

// Credentials are the endpoint + API key a plugin authenticates with.
// Plugins use the same ApiKeys table as any other client; the engine
// resolves the key to a Users row via internal/auth/apikey.go.
type Credentials struct {
	Endpoint string // GraphQL HTTP endpoint, e.g. http://localhost:8080/query
	APIKey   string // Bearer token presented to the server

	// CAFile is a PEM bundle added to the system roots when the client
	// dials the endpoint over TLS (HTTP and WebSocket) — the appliance
	// serves HTTPS with a private CA. Empty means system roots only.
	// Connect copies it from ConnectConfig.CAFile.
	CAFile string

	// Refresh, when non-nil, mints a replacement API key for the same
	// endpoint — used by the SDK to recover when the server no longer
	// recognises APIKey (e.g. omni restarted and forgot its ephemeral
	// bootstrap keys). Bootstrap sets it; enrolled keys leave it nil
	// (renewal arrives on the registration socket), so a rejected
	// configured key stays a loud operator problem instead of being
	// papered over.
	// Must be safe for concurrent use; the client throttles calls to at
	// most one per 10 seconds.
	Refresh func() (string, error)

	// stateDir is where the enrolled key is persisted
	// (<state dir>/omni-credentials.json). Set by Connect, Enroll
	// and readCredentials; empty for socket and dev keys, which are
	// never written to disk. The client swaps keys through
	// SetAPIKey and rewrites the file on every rotation.
	stateDir string
}

// Validate reports a non-nil error when either field is empty —
// catches a forgotten endpoint or key before the first request goes out.
func (c Credentials) Validate() error {
	if c.Endpoint == "" {
		return fmt.Errorf("plugin: credentials missing Endpoint")
	}
	if c.APIKey == "" {
		return fmt.Errorf("plugin: credentials missing APIKey")
	}
	return nil
}

// requireRemoteTLS is the one TLS rule: an endpoint on another machine
// (anything but localhost or a loopback address) must use https (or wss
// for a WebSocket URL) — a key is never sent to another machine without
// TLS. Loopback endpoints and the peer-checked Unix bootstrap socket path
// are unaffected: nothing leaves the machine over them.
//
// **invariant:** every path that sends a credential — Enroll, Connect,
// NewClient (and through it New), and the subscription and handler
// WebSocket dials — refuses a clear-text remote endpoint through here
// before any request goes out.
func requireRemoteTLS(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("plugin: invalid endpoint %q: %w", endpoint, err)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("plugin: invalid endpoint %q: missing host", endpoint)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return nil
	}
	return fmt.Errorf("plugin: endpoint %q must use https: a key is never sent to another machine without TLS", endpoint)
}

// Bootstrap obtains credentials by calling the server's localhost-only
// /plugin/bootstrap endpoint. The server issues an ephemeral API key for
// name (generating one on first call, returning the same key on subsequent
// calls within the same server lifetime). Plugins that run on the same host
// as the server use this instead of a pre-provisioned key — no secrets to
// manage or rotate.
//
// endpoint is the GraphQL endpoint URL (e.g. http://localhost:8080/query);
// the bootstrap call is made to the same host at /plugin/bootstrap.
//
// In production the server serves bootstrap on a Unix socket instead and
// issues the key only when the calling process runs as the plugin's own
// system user (omni-<x> for "<x>-plugin"). Bootstrap uses the socket
// whenever it exists, so a plugin needs no change and no stored key either
// way.
//
// The returned Credentials carry a Refresh that re-calls the bootstrap
// for the same name, so the SDK recovers on its own when a restarted omni
// forgets the key: bootstrap keys live for one omni boot only.
func Bootstrap(endpoint, name string) (Credentials, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bootstrapTimeout)
	defer cancel()
	return BootstrapContext(ctx, endpoint, name)
}

// BootstrapContext obtains credentials like Bootstrap, retrying transient
// failures with capped exponential backoff (bootstrapInitialBackoff to
// bootstrapMaxBackoff) until ctx expires. Transient: a refused or missing
// connection (the server is mid-restart and the socket is absent or
// refusing) and HTTP 5xx. Fatal, never retried: HTTP 400 and 403 — a bad
// request or the peer check refusing this OS user never fixes itself —
// plus any other non-5xx status and an invalid response body.
func BootstrapContext(ctx context.Context, endpoint, name string) (Credentials, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return Credentials{}, fmt.Errorf("plugin: Bootstrap: invalid endpoint %q: %w", endpoint, err)
	}
	_ = u
	body, _ := json.Marshal(struct {
		Name string `json:"name"`
	}{name})
	backoff := bootstrapInitialBackoff
	for {
		creds, retryable, err := bootstrapAttempt(ctx, endpoint, body)
		if err == nil {
			creds.Refresh = func() (string, error) {
				rctx, cancel := context.WithTimeout(context.Background(), refreshCooldown)
				defer cancel()
				refreshed, err := BootstrapContext(rctx, endpoint, name)
				if err != nil {
					return "", err
				}
				return refreshed.APIKey, nil
			}
			return creds, nil
		}
		if !retryable {
			return Credentials{}, err
		}
		select {
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > bootstrapMaxBackoff {
			backoff = bootstrapMaxBackoff
		}
	}
}

// bootstrapAttempt is one bootstrap POST. It reports whether a failure is
// transient (worth retrying while the context lives) or fatal.
func bootstrapAttempt(ctx context.Context, endpoint string, body []byte) (Credentials, bool, error) {
	if err := ctx.Err(); err != nil {
		return Credentials{}, false, err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return Credentials{}, false, fmt.Errorf("plugin: Bootstrap: invalid endpoint %q: %w", endpoint, err)
	}
	client := http.DefaultClient
	bootstrapURL := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/plugin/bootstrap"}).String()
	if _, err := os.Stat(pluginproto.BootstrapSocketPath); err == nil {
		client = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", pluginproto.BootstrapSocketPath)
				},
			},
		}
		// The host is ignored by the dialer; the path routes the request.
		bootstrapURL = "http://omni/plugin/bootstrap"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, bootstrapURL, bytes.NewReader(body))
	if err != nil {
		return Credentials{}, false, fmt.Errorf("plugin: Bootstrap: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Credentials{}, false, ctx.Err()
		}
		return Credentials{}, true, fmt.Errorf("plugin: Bootstrap: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			return Credentials{}, true, fmt.Errorf("plugin: Bootstrap: server returned HTTP %d", resp.StatusCode)
		}
		return Credentials{}, false, fmt.Errorf("plugin: Bootstrap: server returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		APIKey string `json:"api_key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.APIKey == "" {
		return Credentials{}, false, fmt.Errorf("plugin: Bootstrap: invalid response from server")
	}
	return Credentials{
		Endpoint: endpoint,
		APIKey:   result.APIKey,
	}, true, nil
}

// credentialsFileName is the file an enrolled key is persisted as,
// inside the state directory. 0600; the state directory comes from
// ConnectConfig.StateDir (the --state-dir flag), defaulting to systemd's
// $STATE_DIRECTORY via platform.StateDirectory.
const credentialsFileName = "omni-credentials.json"

// credentialsFile is the on-disk shape: endpoint plus key. The server
// never sees this file; it is the plugin's own memory across restarts.
type credentialsFile struct {
	Endpoint string `json:"endpoint"`
	APIKey   string `json:"api_key"`
}

// writeCredentials persists creds atomically (temp file + rename in
// the same directory) with 0600 permissions. An empty dir is an
// error: without a state directory there is nowhere to persist to,
// and silently running unpersisted would lose the rotation.
func writeCredentials(dir string, creds Credentials) error {
	if dir == "" {
		return fmt.Errorf("plugin: no state directory (pass --state-dir)")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("plugin: state directory: %w", err)
	}
	data, err := json.Marshal(credentialsFile{Endpoint: creds.Endpoint, APIKey: creds.APIKey})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".omni-credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("plugin: state directory: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, credentialsFileName)); err != nil {
		return fmt.Errorf("plugin: persisting credentials: %w", err)
	}
	return nil
}

// readCredentials loads persisted credentials: the second result is
// false when no file exists (the caller falls through to the next
// Connect path). A present but invalid file is an error — a corrupt
// state file is an operator problem, not a hint to re-enrol. The
// returned credentials carry no Refresh: renewal arrives as
// credentials frames on the registration socket, not by re-calling.
func readCredentials(dir string) (Credentials, bool, error) {
	if dir == "" {
		return Credentials{}, false, nil
	}
	data, err := os.ReadFile(filepath.Join(dir, credentialsFileName))
	if os.IsNotExist(err) {
		return Credentials{}, false, nil
	}
	if err != nil {
		return Credentials{}, false, fmt.Errorf("plugin: reading credentials: %w", err)
	}
	var f credentialsFile
	if err := json.Unmarshal(data, &f); err != nil || f.Endpoint == "" || f.APIKey == "" {
		return Credentials{}, false, fmt.Errorf("plugin: invalid credentials file")
	}
	return Credentials{Endpoint: f.Endpoint, APIKey: f.APIKey, stateDir: dir}, true, nil
}

// Enroll redeems a one-time enrolment token for a server-issued API
// key: POST /plugin/enroll on the endpoint's host with the plugin
// name and token. The issued key (90-day expiry, rotated on the
// registration socket thereafter) is persisted to stateDir and
// returned with no Refresh. Exported for plugins that want to choose
// their own path; Connect is the usual entry point.
//
// caFile is the private-CA bundle the enrol request trusts (the same
// SDK client the rest of the calls use); empty means system roots only.
// A remote endpoint must use https (see requireRemoteTLS): the token
// is a credential and never goes out in clear text.
func Enroll(ctx context.Context, endpoint, name, token, stateDir, caFile string) (Credentials, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return Credentials{}, fmt.Errorf("plugin: Enroll: invalid endpoint %q: %w", endpoint, err)
	}
	if err := requireRemoteTLS(endpoint); err != nil {
		return Credentials{}, fmt.Errorf("plugin: Enroll: %w", err)
	}
	body, _ := json.Marshal(struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	}{name, token})
	enrollURL := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/plugin/enroll"}).String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, enrollURL, bytes.NewReader(body))
	if err != nil {
		return Credentials{}, fmt.Errorf("plugin: Enroll: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	client, err := httpClientForCA(caFile)
	if err != nil {
		return Credentials{}, fmt.Errorf("plugin: Enroll: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Credentials{}, fmt.Errorf("plugin: Enroll: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Credentials{}, fmt.Errorf("plugin: Enroll: server returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		APIKey string `json:"api_key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.APIKey == "" {
		return Credentials{}, fmt.Errorf("plugin: Enroll: invalid response from server")
	}
	creds := Credentials{Endpoint: endpoint, APIKey: result.APIKey, stateDir: stateDir, CAFile: caFile}
	if err := writeCredentials(stateDir, creds); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

// defaultEndpoint is the dev-install GraphQL endpoint a plugin connects to
// when neither its ini nor --endpoint names one.
const defaultEndpoint = "http://localhost:8080/query"

// ConnectConfig is everything Connect needs beyond the plugin name. None of
// it comes from the environment: the plugin's main fills it from its ini
// (Endpoint), its flags (CAFile, StateDir) and its secrets file
// (EnrollToken) — see ConnectConfigFrom.
type ConnectConfig struct {
	// Endpoint is the GraphQL HTTP endpoint; empty means
	// http://localhost:8080/query.
	Endpoint string
	// CAFile is a PEM bundle added to the system roots for TLS dials
	// (deployment binding, not a tunable); empty means system roots only.
	CAFile string
	// StateDir holds the persisted enrolled key; empty means systemd's
	// StateDirectory (platform.StateDirectory), and empty there too means
	// socket and dev keys only — nothing touches the disk.
	StateDir string
	// EnrollToken is the one-time remote-enrolment token, from the
	// plugin's secrets file (OMNI_ENROLL_TOKEN). Empty means no enrolment.
	EnrollToken string
}

// ConnectConfigFrom assembles a ConnectConfig: endpoint is the plugin's
// ini value (a --endpoint flag in args wins over it), secrets the plugin's
// secrets file (ReadSecrets) supplying OMNI_ENROLL_TOKEN, and args the
// process arguments (os.Args[1:]) supplying --endpoint, --ca-file and
// --state-dir (either --flag=V or --flag V). The environment is never read.
func ConnectConfigFrom(endpoint string, secrets map[string]string, args []string) ConnectConfig {
	if v := flagValue(args, "endpoint"); v != "" {
		endpoint = v
	}
	return ConnectConfig{
		Endpoint:    strings.TrimSpace(endpoint),
		CAFile:      flagValue(args, "ca-file"),
		StateDir:    flagValue(args, "state-dir"),
		EnrollToken: strings.TrimSpace(secrets["OMNI_ENROLL_TOKEN"]),
	}
}

// flagValue reads --name=V or --name V out of args, returning "" when
// absent. Other arguments are ignored, so a plugin without flags of its own
// can pass os.Args[1:] directly.
func flagValue(args []string, name string) string {
	flag := "--" + name
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return strings.TrimSpace(v)
		}
		if a == flag && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
	}
	return ""
}

// Connect picks plugin credentials in order: the peer-checked socket
// (production) → Bootstrap; a stored credentials file (a previous
// enrolment) with Refresh nil; cc.EnrollToken (remote enrolment,
// persisted); otherwise the loopback Bootstrap (development). It is
// the one entry point every official plugin main calls.
func Connect(name string, cc ConnectConfig) (Credentials, error) {
	endpoint := cc.Endpoint
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	if err := requireRemoteTLS(endpoint); err != nil {
		return Credentials{}, fmt.Errorf("plugin: Connect: %w", err)
	}
	creds, err := connect(name, endpoint, cc)
	if err != nil {
		return Credentials{}, err
	}
	creds.CAFile = cc.CAFile
	return creds, nil
}

func connect(name, endpoint string, cc ConnectConfig) (Credentials, error) {
	if _, err := os.Stat(pluginproto.BootstrapSocketPath); err == nil {
		return Bootstrap(endpoint, name)
	}
	dir := cc.StateDir
	if dir == "" {
		dir = platform.StateDirectory()
	}
	if creds, ok, err := readCredentials(dir); err != nil {
		return Credentials{}, err
	} else if ok {
		if err := requireRemoteTLS(creds.Endpoint); err != nil {
			return Credentials{}, fmt.Errorf("plugin: Connect: %w", err)
		}
		return creds, nil
	}
	if cc.EnrollToken != "" {
		return Enroll(context.Background(), endpoint, name, cc.EnrollToken, dir, cc.CAFile)
	}
	return Bootstrap(endpoint, name)
}

// extraRoots returns a certificate pool of the system roots plus the PEM
// bundle in caFile (deployment binding, never a tunable), or nil when caFile
// is empty (system roots as today). The appliance serves HTTPS with a
// private CA; a remote plugin passes --ca-file so its HTTP transport and
// WebSocket TLS dial trust the appliance. An empty or unreadable file is an
// error only when named — empty means "no private CA", not a failure.
func extraRoots(caFile string) (*x509.CertPool, error) {
	if caFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("plugin: CA file: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("plugin: CA file %s: no certificates parsed", caFile)
	}
	return pool, nil
}

// A connection to omni that has been silent for deadConnAfter is asked for a
// sign of life, and closed when none comes within deadConnAnswer; the next
// request dials a new one. HTTP/2 puts every request on one connection, so
// without this a network path that dies fails every request until the kernel
// gives up on the connection, many minutes on. The WebSocket has its own check
// (wsPingInterval).
//
// **invariant:** the two together are less than defaultHTTPTimeout, so a
// request on a dead connection drops it rather than timing out and leaving it
// for the next one.
const (
	deadConnAfter  = 10 * time.Second
	deadConnAnswer = 5 * time.Second
)

// httpClientForCA builds the SDK's HTTP client: the default transport's
// settings with the default timeout, trusting the system roots plus the PEM
// bundle in caFile when named, and dropping connections that stopped answering
// (see deadConnAfter). Enroll and NewClient share it, so CAFile applies to the
// enrol request carrying the one-time token too.
//
// A program that replaced http.DefaultTransport with another RoundTripper gets
// that one as it is, unless caFile is named.
func httpClientForCA(caFile string) (*http.Client, error) {
	roots, err := extraRoots(caFile)
	if err != nil {
		return nil, err
	}
	shared, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		if roots == nil {
			return &http.Client{Timeout: defaultHTTPTimeout, Transport: http.DefaultTransport}, nil
		}
		shared = &http.Transport{ForceAttemptHTTP2: true}
	}
	transport := shared.Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: deadConnAfter, PingTimeout: deadConnAnswer}
	if roots != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	}
	return &http.Client{Timeout: defaultHTTPTimeout, Transport: transport}, nil
}

// caTLSConfig returns a TLS config trusting the system roots plus caFile
// when set (ServerName for the endpoint host), or nil for the defaults.
// Shared by the HTTP client and the WebSocket dial.
func caTLSConfig(caFile, host string) (*tls.Config, error) {
	roots, err := extraRoots(caFile)
	if err != nil {
		return nil, err
	}
	if roots == nil {
		return nil, nil
	}
	return &tls.Config{ServerName: host, RootCAs: roots}, nil
}
