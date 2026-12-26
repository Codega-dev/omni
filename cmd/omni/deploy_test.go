package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const (
	testToken  = "dp.st.prd.SECRET-TOKEN-VALUE"
	testDOTok  = "dop_v1_SECRET_DO_TOKEN"
	testSealer = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=" // 32 bytes
)

// fakeBox is an in-memory box: files, an ordered event log of everything
// deploy did, and scripted failures.
type fakeBox struct {
	files map[string][]byte
	modes map[string]os.FileMode
	ev    []string // "run: ...", "write: path", "fetch", "prompt", "scope: d", "https: d", "ip"
	out   bytes.Buffer

	euid       int
	runFail    func(argv string) error
	promptVal  string
	promptErr  error
	secrets    map[string]string
	secretsErr error
	ip         string
	ipErr      error
	httpsErr   error
	dns        *fakeDO
	b2         *fakeB2
	scopeErr   error
	scopeWrite string // what ensureBackupIni leaves in backup.ini
}

func goodSecrets() map[string]string {
	return map[string]string{
		"DO_API_TOKEN":               testDOTok,
		"B2_FILES_KEY_ID":            "files-id",
		"B2_FILES_APP_KEY":           "files-app-key-value",
		"B2_BACKUP_KEY_ID":           "backup-id",
		"B2_BACKUP_APP_KEY":          "backup-app-key-value",
		"GOOGLE_OAUTH_CLIENT_SECRET": "gs",
		"GOOGLE_OAUTH_CLIENT_ID":     "123.apps.googleusercontent.com",
		"SERVER_SECRETS_KEY":         testSealer,
	}
}

const swapHeader = "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"

const defaultOmniIni = "; omni config\n; GOOGLE_OAUTH_CLIENT_ID =\nOAUTH_REDIRECT_BASE = https://codega.io\n; keep me\nOAUTH_ALLOWED_REDIRECTS = https://codega.io/, https://app.codega.io/\nPORT = 8080\n"

func newFakeBox(t *testing.T) *fakeBox {
	t.Helper()
	b := &fakeBox{
		files:      map[string][]byte{},
		modes:      map[string]os.FileMode{},
		euid:       0,
		secrets:    goodSecrets(),
		ip:         "203.0.113.7",
		dns:        newFakeDO(t, "codega.io"),
		b2:         newFakeB2(t),
		scopeWrite: "B2_PREFIX = backups/omni-test.codega.io\n",
	}
	b.files["/etc/omni/omni.ini"] = []byte(defaultOmniIni)
	b.files["/etc/omni/backup.ini"] = []byte("B2_PREFIX = backups\n")
	b.files["/etc/omni/doppler.token"] = []byte(testToken + "\n")
	b.files["/proc/swaps"] = []byte(swapHeader)
	b.files["/etc/fstab"] = []byte("UUID=1 / xfs defaults 0 0\n")
	return b
}

func (b *fakeBox) deps() deployDeps {
	return deployDeps{
		out: &b.out,
		paths: deployPaths{
			token: "/etc/omni/doppler.token", ini: "/etc/omni/omni.ini", marker: "/etc/omni/deployed-domain",
			backupIni: "/etc/omni/backup.ini", automatic: "/etc/dnf/automatic.conf", omniConfig: "/etc/omni",
			swaps: "/proc/swaps", fstab: "/etc/fstab", selinux: "/sys/fs/selinux/enforce",
		},
		euid: func() int { return b.euid },
		readFile: func(p string) ([]byte, error) {
			v, ok := b.files[p]
			if !ok {
				return nil, fmt.Errorf("open %s: %w", p, os.ErrNotExist)
			}
			return append([]byte(nil), v...), nil
		},
		exists: func(p string) bool { _, ok := b.files[p]; return ok },
		writeFile: func(p string, data []byte, mode os.FileMode) error {
			b.ev = append(b.ev, "write: "+p)
			b.files[p] = append([]byte(nil), data...)
			b.modes[p] = mode
			return nil
		},
		run: func(_ context.Context, name string, args ...string) error {
			argv := strings.Join(append([]string{name}, args...), " ")
			b.ev = append(b.ev, "run: "+argv)
			if b.runFail != nil {
				if err := b.runFail(argv); err != nil {
					return err
				}
			}
			b.swapEffects(name, args)
			return nil
		},
		promptSecret: func(string) (string, error) {
			b.ev = append(b.ev, "prompt")
			return b.promptVal, b.promptErr
		},
		fetchSecrets: func(_ context.Context, tok string) (map[string]string, error) {
			b.ev = append(b.ev, "fetch")
			if tok != strings.TrimSpace(tok) || tok == "" {
				return nil, errors.New("fetch got a bad token")
			}
			return b.secrets, b.secretsErr
		},
		scopeBackupIni: func(d string) error {
			b.ev = append(b.ev, "scope: "+d)
			if b.scopeErr != nil {
				return b.scopeErr
			}
			b.files["/etc/omni/backup.ini"] = []byte(b.scopeWrite)
			return nil
		},
		publicIP: func(context.Context) (string, error) {
			b.ev = append(b.ev, "ip")
			return b.ip, b.ipErr
		},
		dns: dnsClient{base: b.dns.srv.URL, hc: b.dns.srv.Client()},
		b2:  b2Client{base: b.b2.srv.URL, hc: b.b2.srv.Client()},
		checkHTTPS: func(_ context.Context, d string) error {
			b.ev = append(b.ev, "https: "+d)
			return b.httpsErr
		},
	}
}

// swapEffects applies what the swap commands do to the files, so a rerun sees
// the box an interrupted run left behind.
func (b *fakeBox) swapEffects(name string, args []string) {
	switch name {
	case "rm":
		delete(b.files, args[len(args)-1])
	case "mv":
		b.files[args[1]] = b.files[args[0]]
		b.modes[args[1]] = b.modes[args[0]]
		delete(b.files, args[0])
	case "swapon":
		b.files["/proc/swaps"] = []byte(swapHeader + args[0] + "\t\tfile\t\t2097148\t\t0\t\t-2\n")
	}
}

func (b *fakeBox) index(prefix string) int {
	for i, e := range b.ev {
		if strings.HasPrefix(e, prefix) {
			return i
		}
	}
	return -1
}

func (b *fakeBox) has(prefix string) bool { return b.index(prefix) >= 0 }

func (b *fakeBox) deploy(domain string) error {
	return runDeployWith(context.Background(), b.deps(), []string{domain})
}

// fakeB2 answers b2_authorize_account for a few application keys.
type fakeB2 struct {
	srv  *httptest.Server
	keys map[string]fakeB2Key // key id -> key
	hits []string
}

type fakeB2Key struct {
	appKey string
	bucket *string // nil: not limited to a bucket
	caps   []string
	s3     string
}

func b2Str(s string) *string { return &s }

var allB2Caps = []string{"listBuckets", "listFiles", "readFiles", "writeFiles", "deleteFiles", "shareFiles"}

func newFakeB2(t *testing.T) *fakeB2 {
	t.Helper()
	f := &fakeB2{keys: map[string]fakeB2Key{
		"files-id":  {appKey: "files-app-key-value", bucket: b2Str("newfiles"), caps: allB2Caps, s3: "https://s3.us-west-004.backblazeb2.com"},
		"backup-id": {appKey: "backup-app-key-value", bucket: b2Str("newbackup"), caps: allB2Caps, s3: "https://s3.us-west-004.backblazeb2.com"},
	}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/b2api/v2/b2_authorize_account" {
			http.NotFound(w, r)
			return
		}
		id, secret, _ := r.BasicAuth()
		f.hits = append(f.hits, id)
		k, ok := f.keys[id]
		if !ok || k.appKey != secret {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"code":"bad_auth_token","message":"Invalid credentials","status":401}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"s3ApiUrl": k.s3,
			"allowed":  map[string]any{"bucketName": k.bucket, "capabilities": k.caps},
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// fakeDO is an in-memory DigitalOcean DNS API.
type fakeDO struct {
	srv     *httptest.Server
	zones   []string
	records map[string][]doRecord // zone -> records
	posts   []map[string]any
	auth    string
	status  int // when non-zero, every request answers this
}

func newFakeDO(t *testing.T, zones ...string) *fakeDO {
	t.Helper()
	f := &fakeDO{zones: zones, records: map[string][]doRecord{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		if f.status != 0 {
			w.WriteHeader(f.status)
			fmt.Fprint(w, `{"id":"unauthorized","message":"Unable to authenticate you"}`)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/domains":
			var ds []doDomain
			for _, z := range f.zones {
				ds = append(ds, doDomain{Name: z})
			}
			json.NewEncoder(w).Encode(map[string]any{"domains": ds})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/records"):
			zone := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/domains/"), "/records")
			want := r.URL.Query().Get("name")
			var out []doRecord
			for _, rec := range f.records[zone] {
				full := zone
				if rec.Name != "@" {
					full = rec.Name + "." + zone
				}
				if want == "" || full == want {
					out = append(out, rec)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"domain_records": out})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/records"):
			zone := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/domains/"), "/records")
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.posts = append(f.posts, body)
			f.records[zone] = append(f.records[zone], doRecord{ID: len(f.posts), Type: body["type"].(string), Name: body["name"].(string), Data: body["data"].(string)})
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"domain_record":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestValidateDeployDomain(t *testing.T) {
	good := []string{"omni-test.codega.io", "a.b", "codega.io", "x1.y-z.example.com"}
	bad := []string{
		"", "localhost", "https://omni.codega.io", "omni.codega.io/", "omni.codega.io:443",
		"Omni.codega.io", "-d", "--help", "omni.codega.io.", "10.0.0.1", "a b.io", "-x.io", "x-.io",
		"omni.codega.io/path", "user@omni.codega.io", strings.Repeat("a", 64) + ".io",
	}
	for _, d := range good {
		if err := validateDeployDomain(d); err != nil {
			t.Errorf("%q rejected: %v", d, err)
		}
	}
	for _, d := range bad {
		if err := validateDeployDomain(d); err == nil {
			t.Errorf("%q accepted", d)
		}
	}
}

func TestDeployArgumentsAreExactlyOneDomain(t *testing.T) {
	for _, args := range [][]string{nil, {"a.io", "b.io"}, {"--force"}, {"https://a.io"}, {"A.io"}, {"nodot"}} {
		b := newFakeBox(t)
		err := runDeployWith(context.Background(), b.deps(), args)
		var ue *deployUsageError
		if !errors.As(err, &ue) {
			t.Errorf("args %v: err = %v, want a usage error", args, err)
		}
		if len(b.ev) != 0 {
			t.Errorf("args %v: a bad command line must touch nothing, did %v", args, b.ev)
		}
	}
}

func TestDeployNeedsRoot(t *testing.T) {
	b := newFakeBox(t)
	b.euid = 1000
	err := b.deploy("omni-test.codega.io")
	var se *deployStepError
	if !errors.As(err, &se) || se.n != 1 || !strings.Contains(err.Error(), "root") {
		t.Fatalf("err = %v, want a step 1 root error", err)
	}
	if len(b.ev) != 0 {
		t.Errorf("non-root run touched the box: %v", b.ev)
	}
}

func TestDeployRefusesADifferentDomain(t *testing.T) {
	t.Run("marker", func(t *testing.T) {
		b := newFakeBox(t)
		b.files["/etc/omni/deployed-domain"] = []byte("other.codega.io\n")
		err := b.deploy("omni-test.codega.io")
		if err == nil || !strings.Contains(err.Error(), "already deployed as other.codega.io") {
			t.Fatalf("err = %v", err)
		}
		if b.has("run:") || b.has("fetch") {
			t.Errorf("refused deploy still acted: %v", b.ev)
		}
	})
	t.Run("ini already names another domain", func(t *testing.T) {
		b := newFakeBox(t)
		b.files["/etc/omni/omni.ini"] = []byte("OAUTH_REDIRECT_BASE = https://acme.codega.io\n")
		if err := b.deploy("omni-test.codega.io"); err == nil || !strings.Contains(err.Error(), "acme.codega.io") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the packaged default is not a deployment", func(t *testing.T) {
		b := newFakeBox(t)
		if err := b.deploy("omni-test.codega.io"); err != nil {
			t.Fatalf("fresh box with the default ini: %v", err)
		}
	})
	t.Run("same domain again", func(t *testing.T) {
		b := newFakeBox(t)
		b.files["/etc/omni/deployed-domain"] = []byte("omni-test.codega.io\n")
		if err := b.deploy("omni-test.codega.io"); err != nil {
			t.Fatalf("rerun: %v", err)
		}
	})
}

func TestDeployTokenFromFileIsReusedAndSecured(t *testing.T) {
	b := newFakeBox(t)
	b.files["/etc/omni/doppler.token"] = []byte("  " + testToken + " \n\n")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if b.has("prompt") {
		t.Error("prompted although the token file has a token")
	}
	if m := b.modes["/etc/omni/doppler.token"]; m != 0o600 {
		t.Errorf("token file mode = %o, want 600", m)
	}
}

func TestDeployPromptsAndSavesTheToken(t *testing.T) {
	for _, existing := range []string{"", "  \n"} {
		b := newFakeBox(t)
		if existing == "" {
			delete(b.files, "/etc/omni/doppler.token")
		} else {
			b.files["/etc/omni/doppler.token"] = []byte(existing)
		}
		b.promptVal = testToken + "\r\n"
		if err := b.deploy("omni-test.codega.io"); err != nil {
			t.Fatal(err)
		}
		if got := string(b.files["/etc/omni/doppler.token"]); got != testToken+"\n" {
			t.Errorf("saved token = %q", got)
		}
		if m := b.modes["/etc/omni/doppler.token"]; m != 0o600 {
			t.Errorf("token file mode = %o, want 600", m)
		}
	}
}

func TestDeployPromptFailureNamesTheFile(t *testing.T) {
	b := newFakeBox(t)
	delete(b.files, "/etc/omni/doppler.token")
	b.promptErr = errors.New("stdin is not a terminal")
	err := b.deploy("omni-test.codega.io")
	if err == nil || !strings.Contains(err.Error(), "/etc/omni/doppler.token") {
		t.Fatalf("err = %v", err)
	}
	if b.has("run:") {
		t.Errorf("went on without a token: %v", b.ev)
	}
	b = newFakeBox(t)
	delete(b.files, "/etc/omni/doppler.token")
	b.promptVal = "   "
	if err := b.deploy("omni-test.codega.io"); err == nil {
		t.Fatal("an empty token was accepted")
	}
}

// The metadata guard is the first thing that runs, ahead of anything that
// reads the Doppler config or starts the stack.
func TestDeployClosesMetadataBeforeAnythingStarts(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	guard := b.index("run: systemctl enable --now omni-metadata-guard.service")
	if guard < 0 {
		t.Fatalf("no guard start in %v", b.ev)
	}
	for _, later := range []string{"fetch", "ip", "run: systemctl restart omni-provision.service", "run: firewall-cmd", "run: systemctl enable omni.target", "run: systemctl daemon-reload"} {
		if i := b.index(later); i < guard {
			t.Errorf("%q at %d runs before the guard at %d: %v", later, i, guard, b.ev)
		}
	}
	if i := b.index("run: nft list table inet omni_metadata_guard"); i < guard {
		t.Errorf("the guard is not verified after starting it: %v", b.ev)
	}
}

func TestDeployStopsWhenTheGuardFails(t *testing.T) {
	for _, failing := range []string{"systemctl enable --now omni-metadata-guard.service", "nft list table inet omni_metadata_guard"} {
		b := newFakeBox(t)
		b.runFail = func(argv string) error {
			if argv == failing {
				return errors.New("boom")
			}
			return nil
		}
		err := b.deploy("omni-test.codega.io")
		var se *deployStepError
		if !errors.As(err, &se) || se.n != 4 {
			t.Fatalf("%s: err = %v, want step 4", failing, err)
		}
		if b.has("fetch") || b.has("run: systemctl restart") || b.has("run: firewall-cmd") {
			t.Errorf("%s: carried on past a failed guard: %v", failing, b.ev)
		}
	}
}

func TestDeployListsEveryMissingSecretOnce(t *testing.T) {
	b := newFakeBox(t)
	delete(b.secrets, "SERVER_SECRETS_KEY")
	delete(b.secrets, "DO_API_TOKEN")
	b.secrets["B2_BACKUP_KEY_ID"] = "  "
	err := b.deploy("omni-test.codega.io")
	var se *deployStepError
	if !errors.As(err, &se) || se.n != 5 {
		t.Fatalf("err = %v, want step 5", err)
	}
	msg := err.Error()
	for _, want := range []string{"DO_API_TOKEN", "B2_BACKUP_KEY_ID", "SERVER_SECRETS_KEY", "openssl rand -base64 32", "only in Doppler", "will not start"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "B2_FILES_KEY_ID") {
		t.Errorf("names a secret that is present:\n%s", msg)
	}
	if b.has("write: /etc/omni/omni.ini") || b.has("write: /etc/omni/deployed-domain") || b.has("run: systemctl restart") {
		t.Errorf("changed the box with secrets missing: %v", b.ev)
	}
}

func TestDeployRejectsMalformedServerSecretsKey(t *testing.T) {
	b := newFakeBox(t)
	b.secrets["SERVER_SECRETS_KEY"] = "short"
	err := b.deploy("omni-test.codega.io")
	if err == nil || !strings.Contains(err.Error(), "not 32 random bytes") {
		t.Fatalf("err = %v", err)
	}
}

func TestDeploySecretsFetchFailureNeverShowsTheToken(t *testing.T) {
	b := newFakeBox(t)
	b.secretsErr = errors.New("download failed for token " + testToken)
	err := b.deploy("omni-test.codega.io")
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("err = %v (must be set and redacted)", err)
	}
}

func TestDeployWritesTheConfig(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	ini := string(b.files["/etc/omni/omni.ini"])
	want := "; omni config\n; GOOGLE_OAUTH_CLIENT_ID =\nOAUTH_REDIRECT_BASE = https://omni-test.codega.io\n; keep me\nOAUTH_ALLOWED_REDIRECTS = https://omni-test.codega.io/\nPORT = 8080\nB2_BUCKET = newfiles\nB2_REGION = us-west-004\nGOOGLE_OAUTH_CLIENT_ID = 123.apps.googleusercontent.com\n"
	if ini != want {
		t.Errorf("omni.ini =\n%s\nwant\n%s", ini, want)
	}
	if got := string(b.files["/etc/omni/deployed-domain"]); got != "omni-test.codega.io\n" {
		t.Errorf("marker = %q", got)
	}
	if !b.has("scope: omni-test.codega.io") {
		t.Errorf("backup.ini was not scoped: %v", b.ev)
	}
	if got := string(b.files["/etc/omni/backup.ini"]); got != "B2_PREFIX = backups/omni-test.codega.io\nB2_BACKUP_BUCKET = newbackup\n" {
		t.Errorf("backup.ini = %q", got)
	}
}

// Bad Backblaze keys fail at step 5, before DNS, the firewall, or any change
// to the box, and the message names the Doppler secret and never a key value.
func TestDeployChecksBackblazeKeysEarly(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(b *fakeBox)
		want   []string
	}{
		{"rejected files key", func(b *fakeBox) { b.secrets["B2_FILES_APP_KEY"] = "wrong-value" }, []string{"B2_FILES_KEY_ID / B2_FILES_APP_KEY", "HTTP 401"}},
		{"rejected backup key", func(b *fakeBox) { b.secrets["B2_BACKUP_KEY_ID"] = "nobody" }, []string{"B2_BACKUP_KEY_ID / B2_BACKUP_APP_KEY", "HTTP 401"}},
		{"files key not limited to a bucket", func(b *fakeBox) {
			k := b.b2.keys["files-id"]
			k.bucket = nil
			b.b2.keys["files-id"] = k
		}, []string{"B2_FILES_KEY_ID / B2_FILES_APP_KEY", "not limited to one bucket"}},
		{"backup key lacks deleteFiles", func(b *fakeBox) {
			k := b.b2.keys["backup-id"]
			k.caps = []string{"listBuckets", "listFiles", "readFiles", "writeFiles"}
			b.b2.keys["backup-id"] = k
		}, []string{"B2_BACKUP_KEY_ID / B2_BACKUP_APP_KEY", "newbackup", "deleteFiles"}},
		{"both keys on one bucket", func(b *fakeBox) {
			k := b.b2.keys["backup-id"]
			k.bucket = b2Str("newfiles")
			b.b2.keys["backup-id"] = k
		}, []string{"both for bucket newfiles"}},
		{"no usable endpoint", func(b *fakeBox) {
			k := b.b2.keys["files-id"]
			k.s3 = "https://example.com"
			b.b2.keys["files-id"] = k
		}, []string{"B2_FILES_KEY_ID", "S3 endpoint"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newFakeBox(t)
			c.mutate(b)
			err := b.deploy("omni-test.codega.io")
			var se *deployStepError
			if !errors.As(err, &se) || se.n != 5 {
				t.Fatalf("err = %v, want step 5", err)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("message lacks %q: %v", w, err)
				}
			}
			for _, secret := range []string{"files-app-key-value", "backup-app-key-value", "wrong-value"} {
				if strings.Contains(err.Error(), secret) || strings.Contains(b.out.String(), secret) {
					t.Errorf("a key value reached the output: %v", err)
				}
			}
			if b.has("ip") || b.has("run: firewall-cmd") || b.has("run: systemctl restart") || b.has("write: /etc/omni/omni.ini") || b.has("write: /etc/omni/deployed-domain") {
				t.Errorf("changed the box despite bad keys: %v", b.ev)
			}
			if len(b.dns.posts) != 0 {
				t.Error("created DNS despite bad keys")
			}
		})
	}
}

func TestDeployChecksBackblazeBeforeDNS(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if len(b.b2.hits) != 2 || b.b2.hits[0] != "files-id" || b.b2.hits[1] != "backup-id" {
		t.Errorf("b2 authorize calls = %v", b.b2.hits)
	}
}

// DNS uses the DigitalOcean token for domains only: its scope is domains.
func TestDeployCallsOnlyDomainEndpointsWithTheDOToken(t *testing.T) {
	var paths []string
	b := newFakeBox(t)
	inner := b.dns.srv.Config.Handler
	b.dns.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		inner.ServeHTTP(w, r)
	})
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, "/v2/domains") {
			t.Errorf("DigitalOcean endpoint %s is outside the domains scope", p)
		}
	}
}

func TestDeployFailsWhenBackupIniStaysUnscoped(t *testing.T) {
	b := newFakeBox(t)
	b.scopeWrite = "B2_PREFIX = backups\n"
	err := b.deploy("omni-test.codega.io")
	var se *deployStepError
	if !errors.As(err, &se) || se.n != 6 || !strings.Contains(err.Error(), "backups/omni-test.codega.io") {
		t.Fatalf("err = %v", err)
	}
	if b.has("run: systemctl restart") {
		t.Error("started the stack with an unscoped backup prefix")
	}
	b = newFakeBox(t)
	delete(b.files, "/etc/omni/backup.ini")
	b.scopeErr = nil
	b.scopeWrite = ""
	// scope writes an empty file; verify must pass (nothing unscoped), and a
	// truly absent file must fail.
	delete(b.files, "/etc/omni/backup.ini")
	d := b.deps()
	d.scopeBackupIni = func(string) error { return nil }
	if err := runDeployWith(context.Background(), d, []string{"omni-test.codega.io"}); err == nil || !strings.Contains(err.Error(), "omni-backup") {
		t.Fatalf("missing backup.ini: err = %v", err)
	}
}

func TestDeployWithoutGoogleClientIDSaysSo(t *testing.T) {
	b := newFakeBox(t)
	delete(b.secrets, "GOOGLE_OAUTH_CLIENT_ID")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b.files["/etc/omni/omni.ini"]), "GOOGLE_OAUTH_CLIENT_ID = ") {
		t.Error("wrote a client id that Doppler does not have")
	}
	if !strings.Contains(b.out.String(), "nobody can") {
		t.Errorf("no warning about the missing client id:\n%s", b.out.String())
	}
	// An id already in omni.ini counts.
	b = newFakeBox(t)
	delete(b.secrets, "GOOGLE_OAUTH_CLIENT_ID")
	b.files["/etc/omni/omni.ini"] = []byte(defaultOmniIni + "GOOGLE_OAUTH_CLIENT_ID = mine\n")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.out.String(), "nobody can") {
		t.Error("warned although omni.ini has a client id")
	}
}

func TestSetIniValues(t *testing.T) {
	in := "# top\nA = 1\n; B = commented\n\nB=old\nB = dup\n"
	got := setIniValues(in, [][2]string{{"B", "new"}, {"C", "3"}})
	want := "# top\nA = 1\n; B = commented\n\nB = new\nC = 3\n"
	if got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
	if again := setIniValues(got, [][2]string{{"B", "new"}, {"C", "3"}}); again != got {
		t.Errorf("not idempotent: %q", again)
	}
	if got := setIniValues("", [][2]string{{"K", "v"}}); got != "K = v\n" {
		t.Errorf("empty file: %q", got)
	}
	if got := setIniValues("A = 1", [][2]string{{"K", "v"}}); got != "A = 1\nK = v\n" {
		t.Errorf("no trailing newline: %q", got)
	}
}

func TestDeployDNS(t *testing.T) {
	const domain = "omni-test.codega.io"
	t.Run("creates the record", func(t *testing.T) {
		b := newFakeBox(t)
		if err := b.deploy(domain); err != nil {
			t.Fatal(err)
		}
		if len(b.dns.posts) != 1 {
			t.Fatalf("posts = %v", b.dns.posts)
		}
		p := b.dns.posts[0]
		if p["type"] != "A" || p["name"] != "omni-test" || p["data"] != "203.0.113.7" {
			t.Errorf("record = %v", p)
		}
		if b.dns.auth != "Bearer "+testDOTok {
			t.Errorf("auth header = %q", b.dns.auth)
		}
	})
	t.Run("an existing right record is left alone", func(t *testing.T) {
		b := newFakeBox(t)
		b.dns.records["codega.io"] = []doRecord{{ID: 1, Type: "A", Name: "omni-test", Data: "203.0.113.7"}, {ID: 2, Type: "TXT", Name: "omni-test", Data: "x"}}
		if err := b.deploy(domain); err != nil {
			t.Fatal(err)
		}
		if len(b.dns.posts) != 0 {
			t.Errorf("posted %v", b.dns.posts)
		}
	})
	for _, rec := range []doRecord{
		{Type: "A", Name: "omni-test", Data: "198.51.100.9"},
		{Type: "AAAA", Name: "omni-test", Data: "2001:db8::1"},
		{Type: "CNAME", Name: "omni-test", Data: "elsewhere.example.com."},
	} {
		t.Run("refuses "+rec.Type, func(t *testing.T) {
			b := newFakeBox(t)
			b.dns.records["codega.io"] = []doRecord{rec}
			err := b.deploy(domain)
			var se *deployStepError
			if !errors.As(err, &se) || se.n != 7 || !strings.Contains(err.Error(), "Not changing it") {
				t.Fatalf("err = %v", err)
			}
			if len(b.dns.posts) != 0 {
				t.Errorf("wrote DNS despite a conflicting record: %v", b.dns.posts)
			}
			if b.has("run: firewall-cmd") || b.has("run: systemctl restart") {
				t.Errorf("went on past the DNS refusal: %v", b.ev)
			}
		})
	}
	t.Run("a record of another name does not matter", func(t *testing.T) {
		b := newFakeBox(t)
		b.dns.records["codega.io"] = []doRecord{{Type: "A", Name: "other", Data: "198.51.100.9"}}
		if err := b.deploy(domain); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no zone", func(t *testing.T) {
		b := newFakeBox(t)
		b.dns.zones = []string{"example.org"}
		err := b.deploy(domain)
		if err == nil || !strings.Contains(err.Error(), "no DNS zone") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the longest zone wins and the apex is @", func(t *testing.T) {
		if got := zoneFor([]string{"io", "codega.io", "xcodega.io", "a.codega.io"}, "x.a.codega.io"); got != "a.codega.io" {
			t.Errorf("zone = %q", got)
		}
		if got := zoneFor([]string{"codega.io"}, "notcodega.io"); got != "" {
			t.Errorf("suffix without a dot matched: %q", got)
		}
		b := newFakeBox(t)
		b.dns.zones = []string{"codega.io"}
		if _, err := b.deps().dns.ensureARecord(context.Background(), "t", "codega.io", "203.0.113.7"); err != nil {
			t.Fatal(err)
		}
		if b.dns.posts[0]["name"] != "@" {
			t.Errorf("apex record = %v", b.dns.posts[0])
		}
	})
	t.Run("a rejected token", func(t *testing.T) {
		b := newFakeBox(t)
		b.dns.status = http.StatusUnauthorized
		err := b.deploy(domain)
		if err == nil || !strings.Contains(err.Error(), "rejected DO_API_TOKEN") || strings.Contains(err.Error(), testDOTok) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestDetectPublicIP(t *testing.T) {
	meta := func(ip string, err error) func(context.Context) (string, error) {
		return func(context.Context) (string, error) { return ip, err }
	}
	out := func(ip string, err error) func() (string, error) { return func() (string, error) { return ip, err } }
	ctx := context.Background()
	if ip, err := detectPublicIP(ctx, meta("203.0.113.7\n", nil), out("10.0.0.2", nil)); err != nil || ip != "203.0.113.7" {
		t.Errorf("metadata: %q, %v", ip, err)
	}
	if ip, err := detectPublicIP(ctx, meta("", errors.New("no metadata")), out("198.51.100.4", nil)); err != nil || ip != "198.51.100.4" {
		t.Errorf("outbound fallback: %q, %v", ip, err)
	}
	// A private metadata answer is not trusted either.
	if ip, err := detectPublicIP(ctx, meta("10.1.2.3", nil), out("198.51.100.4", nil)); err != nil || ip != "198.51.100.4" {
		t.Errorf("private metadata: %q, %v", ip, err)
	}
	for _, private := range []string{"10.0.0.2", "192.168.1.5", "172.16.0.1", "100.64.0.9", "127.0.0.1", "169.254.1.1", "::1", "garbage", ""} {
		if _, err := detectPublicIP(ctx, meta("", errors.New("x")), out(private, nil)); err == nil {
			t.Errorf("accepted %q as a public address", private)
		}
	}
}

func TestLiveMetadataIPv4(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok" {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		fmt.Fprint(w, "203.0.113.7\n")
	}))
	defer srv.Close()
	if ip, err := liveMetadataIPv4(srv.URL + "/ok")(context.Background()); err != nil || ip != "203.0.113.7" {
		t.Errorf("ok: %q, %v", ip, err)
	}
	if _, err := liveMetadataIPv4(srv.URL + "/missing")(context.Background()); err == nil {
		t.Error("a 404 was accepted")
	}
}

func TestDeployFirewallAndUpdates(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	var fw []string
	for _, e := range b.ev {
		if strings.HasPrefix(e, "run: firewall-cmd") || e == "run: systemctl enable --now firewalld" {
			fw = append(fw, strings.TrimPrefix(e, "run: "))
		}
	}
	want := []string{"systemctl enable --now firewalld", "firewall-cmd --permanent --add-service=http", "firewall-cmd --permanent --add-service=https", "firewall-cmd --permanent --remove-service=cockpit", "firewall-cmd --reload"}
	if strings.Join(fw, "|") != strings.Join(want, "|") {
		t.Errorf("firewall commands = %v, want %v", fw, want)
	}
	for _, e := range b.ev {
		if strings.Contains(e, "ssh") {
			t.Errorf("touched ssh: %s", e)
		}
	}
	if conf := string(b.files["/etc/dnf/automatic.conf"]); !strings.Contains(conf, "upgrade_type = security") || !strings.Contains(conf, "apply_updates = yes") {
		t.Errorf("automatic.conf = %q", conf)
	}
	if !b.has("run: systemctl enable --now dnf-automatic-install.timer omni-update.timer") {
		t.Errorf("update timers not enabled: %v", b.ev)
	}
}

func TestDeployStartsTheStackWithRestart(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	reload := b.index("run: systemctl daemon-reload")
	enable := b.index("run: systemctl enable omni.target")
	restart := b.index("run: systemctl restart omni-provision.service")
	if !(reload >= 0 && reload < enable && enable < restart) {
		t.Errorf("order wrong: reload %d enable %d restart %d: %v", reload, enable, restart, b.ev)
	}
	if b.has("run: systemctl start omni-provision") {
		t.Error("used start: a rerun would not run again (RemainAfterExit)")
	}
	if httpsAt := b.index("https:"); httpsAt < restart {
		t.Error("checked https before the stack was started")
	}
}

func TestDeployReportsTheFailingStep(t *testing.T) {
	b := newFakeBox(t)
	b.runFail = func(argv string) error {
		if strings.HasPrefix(argv, "systemctl restart omni-provision") {
			return errors.New("Job for omni-provision.service failed")
		}
		return nil
	}
	err := b.deploy("omni-test.codega.io")
	var se *deployStepError
	if !errors.As(err, &se) || se.n != 10 || b.has("https:") {
		t.Fatalf("err = %v, events %v", err, b.ev)
	}

	b = newFakeBox(t)
	b.httpsErr = errors.New("certificate is valid for other.example")
	err = b.deploy("omni-test.codega.io")
	if !errors.As(err, &se) || se.n != 11 {
		t.Fatalf("err = %v", err)
	}
}

func TestDeployPrintsNextSteps(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	out := b.out.String()
	for _, want := range []string{
		"https://omni-test.codega.io/auth/google/callback",
		"admin grant --email",
		"signup-rule add --domain",
		"https://omni-test.codega.io/mcp",
		"[1/12]", "[12/12]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// The callback path printed for Google is the one the server registers.
func TestGoogleCallbackPathMatchesTheHandler(t *testing.T) {
	src, err := os.ReadFile("oidc.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `redirectBase+"`+googleCallbackPath+`"`) {
		t.Errorf("oidc.go no longer registers redirectBase + %q", googleCallbackPath)
	}
}

// Nothing deploy prints, runs, or writes outside the token file carries a token.
func TestDeployNeverLeaksTheTokens(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	surfaces := append([]string{b.out.String()}, b.ev...)
	for _, s := range surfaces {
		for _, tok := range []string{testToken, testDOTok, "SECRET", "files-app-key-value", "backup-app-key-value"} {
			if strings.Contains(s, tok) {
				t.Errorf("a token reached %q", s)
			}
		}
	}
	for path, data := range b.files {
		if path != "/etc/omni/doppler.token" && strings.Contains(string(data), testToken) {
			t.Errorf("the Doppler token was written to %s", path)
		}
	}
}

// A failure at any step leaves the box so that the same command, once the
// cause is fixed, finishes the job; a finished deploy rerun changes nothing.
func TestDeployRerunsAfterAPartialFailure(t *testing.T) {
	const domain = "omni-test.codega.io"
	b := newFakeBox(t)
	b.dns.records["codega.io"] = []doRecord{{Type: "A", Name: "omni-test", Data: "198.51.100.9"}}
	if err := b.deploy(domain); err == nil {
		t.Fatal("expected the DNS refusal")
	}
	// The operator removes the stale record; the box already carries the
	// marker and the ini from the first attempt.
	b.dns.records["codega.io"] = nil
	b.ev = nil
	if err := b.deploy(domain); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if !b.has("run: systemctl restart omni-provision.service") || len(b.dns.posts) != 1 {
		t.Errorf("rerun did not finish: %v posts=%v", b.ev, b.dns.posts)
	}
	before := string(b.files["/etc/omni/omni.ini"])
	b.ev = nil
	if err := b.deploy(domain); err != nil {
		t.Fatalf("second rerun: %v", err)
	}
	if string(b.files["/etc/omni/omni.ini"]) != before || b.has("write: /etc/omni/omni.ini") {
		t.Error("a finished deploy rewrote omni.ini")
	}
	if len(b.dns.posts) != 1 {
		t.Errorf("a finished deploy created DNS again: %v", b.dns.posts)
	}
	if !b.has("run: systemctl restart omni-provision.service") {
		t.Error("a rerun must restart provision so it really converges again")
	}
}

func TestDeploySecretsProblemMessage(t *testing.T) {
	if msg := deploySecretsProblem(goodSecrets()); msg != "" {
		t.Fatalf("complete secrets reported: %s", msg)
	}
	msg := deploySecretsProblem(map[string]string{})
	for _, name := range deployRequiredSecrets {
		if !strings.Contains(msg, name) {
			t.Errorf("empty map: %s not named", name)
		}
	}
	if strings.Count(msg, "Doppler is missing") != 1 {
		t.Errorf("not one message:\n%s", msg)
	}
}

func TestCheckHTTPSVerifiesTheCertificateForTheDomain(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" && r.Host == "example.com" {
			fmt.Fprint(w, "ok")
			return
		}
		http.Error(w, "no", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	pool := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	cfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	addr := srv.Listener.Addr().String()
	ctx := context.Background()

	// The test certificate is valid for example.com: connecting to the local
	// address while naming the domain works.
	if err := checkHTTPSAt(ctx, "example.com", addr, cfg, 0); err != nil {
		t.Errorf("valid certificate for the domain: %v", err)
	}
	// A domain the certificate is not valid for fails, whatever address we dial.
	if err := checkHTTPSAt(ctx, "omni-test.codega.io", addr, cfg, 0); err == nil || !strings.Contains(err.Error(), "omni-test.codega.io") {
		t.Errorf("certificate for the wrong domain accepted: %v", err)
	}
	// An untrusted certificate fails.
	if err := checkHTTPSAt(ctx, "example.com", addr, &tls.Config{MinVersion: tls.VersionTLS12}, 0); err == nil {
		t.Error("untrusted certificate accepted")
	}
	// A non-200 answer fails.
	srv2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 500) }))
	defer srv2.Close()
	cfg2 := &tls.Config{RootCAs: srv2.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, MinVersion: tls.VersionTLS12}
	if err := checkHTTPSAt(ctx, "example.com", srv2.Listener.Addr().String(), cfg2, 0); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("HTTP 500 accepted: %v", err)
	}
}

// swapCmds is the swap commands deploy ran, in order.
func (b *fakeBox) swapCmds() []string {
	var out []string
	for _, e := range b.ev {
		for _, p := range []string{"run: rm -f /swapfile", "run: dd ", "run: mkswap", "run: mv /swapfile", "run: restorecon", "run: swapon", "write: /swapfile", "write: /etc/fstab"} {
			if strings.HasPrefix(e, p) {
				out = append(out, e)
			}
		}
	}
	return out
}

func TestDeploySwapIsCreatedWhenTheBoxHasNone(t *testing.T) {
	b := newFakeBox(t)
	b.files["/sys/fs/selinux/enforce"] = []byte("1")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"run: rm -f /swapfile.omni-new",
		"write: /swapfile.omni-new",
		"run: dd if=/dev/zero of=/swapfile.omni-new bs=1M count=2048 status=none",
		"run: mkswap /swapfile.omni-new",
		"run: mv /swapfile.omni-new /swapfile",
		"run: restorecon -F /swapfile",
		"run: swapon /swapfile",
		"write: /etc/fstab",
	}
	if got := b.swapCmds(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("swap commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if m := b.modes["/swapfile"]; m != 0o600 {
		t.Errorf("/swapfile mode = %o, want 600", m)
	}
	if !strings.Contains(string(b.files["/etc/fstab"]), "/swapfile none swap sw 0 0\n") || !strings.HasPrefix(string(b.files["/etc/fstab"]), "UUID=1 / xfs defaults 0 0\n") {
		t.Errorf("fstab = %q", b.files["/etc/fstab"])
	}
	if sw, start := b.index("run: swapon"), b.index("run: systemctl restart omni-provision.service"); sw < 0 || sw > start {
		t.Errorf("swap after the server started: swapon %d, start %d", sw, start)
	}
	if !strings.Contains(b.out.String(), "[9/12] created and enabled 2048 MB of swap") {
		t.Errorf("output:\n%s", b.out.String())
	}
}

func TestDeploySwapSkipsRestorecon_WithoutSELinux(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if b.has("run: restorecon") || !b.has("run: swapon /swapfile") {
		t.Errorf("events: %v", b.ev)
	}
}

func TestDeploySwapSkipsWhenTheBoxHasSwap(t *testing.T) {
	b := newFakeBox(t)
	b.files["/proc/swaps"] = []byte(swapHeader + "/dev/zram0\t\tpartition\t\t1024\t\t0\t\t100\n")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if got := b.swapCmds(); len(got) != 0 {
		t.Errorf("touched swap on a box with swap: %v", got)
	}
	if !strings.Contains(b.out.String(), "[9/12] the box already has swap; left alone") {
		t.Errorf("output:\n%s", b.out.String())
	}
}

// A second deploy finds /swapfile active and in fstab, and changes nothing.
func TestDeploySwapRerunChangesNothing(t *testing.T) {
	b := newFakeBox(t)
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	fstab := string(b.files["/etc/fstab"])
	b.ev = nil
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if got := b.swapCmds(); len(got) != 0 || string(b.files["/etc/fstab"]) != fstab {
		t.Errorf("rerun changed swap: %v, fstab %q", got, b.files["/etc/fstab"])
	}
}

// Interrupted after swapon, before the fstab line: the rerun adds the line
// and nothing else.
func TestDeploySwapActiveButNotInFstab(t *testing.T) {
	b := newFakeBox(t)
	b.files["/swapfile"] = []byte("swap")
	b.files["/proc/swaps"] = []byte(swapHeader + "/swapfile\t\tfile\t\t2097148\t\t0\t\t-2\n")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	want := "run: swapon"
	if b.has(want) || b.has("run: dd") || !b.has("write: /etc/fstab") {
		t.Errorf("events: %v", b.ev)
	}
}

// Interrupted while the file was being filled: the stage file is dropped and
// the whole thing is built again; /swapfile never existed half made.
func TestDeploySwapRerunAfterInterruptedAllocation(t *testing.T) {
	b := newFakeBox(t)
	b.files["/swapfile.omni-new"] = []byte("half")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if rm, dd := b.index("run: rm -f /swapfile.omni-new"), b.index("run: dd"); rm < 0 || rm > dd {
		t.Errorf("stale stage file not removed before dd: %v", b.ev)
	}
	if _, stale := b.files["/swapfile.omni-new"]; stale || !b.has("run: swapon /swapfile") {
		t.Errorf("events: %v", b.ev)
	}
}

// Interrupted between the rename and swapon: the complete /swapfile is
// reused (no dd), enabled, and added to fstab.
func TestDeploySwapRerunWithACompleteFileNotYetEnabled(t *testing.T) {
	b := newFakeBox(t)
	b.files["/swapfile"] = []byte("swap")
	if err := b.deploy("omni-test.codega.io"); err != nil {
		t.Fatal(err)
	}
	if b.has("run: dd") || b.has("run: mkswap") || !b.has("run: swapon /swapfile") || !b.has("write: /etc/fstab") {
		t.Errorf("events: %v", b.ev)
	}
}

func TestDeploySwapFailuresNameStepNine(t *testing.T) {
	for _, failing := range []string{"dd ", "mkswap", "swapon"} {
		b := newFakeBox(t)
		b.runFail = func(argv string) error {
			if strings.HasPrefix(argv, failing) {
				return errors.New("boom")
			}
			return nil
		}
		err := b.deploy("omni-test.codega.io")
		var se *deployStepError
		if !errors.As(err, &se) || se.n != 9 || b.has("run: systemctl restart omni-provision") {
			t.Errorf("%s: err = %v", failing, err)
		}
		if failing == "dd " {
			if _, left := b.files["/swapfile.omni-new"]; left {
				t.Error("a failed allocation left the stage file")
			}
		}
		if _, half := b.files["/swapfile"]; half && failing != "swapon" {
			t.Errorf("%s: /swapfile exists half made", failing)
		}
	}
}
