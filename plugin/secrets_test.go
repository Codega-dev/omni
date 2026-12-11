package plugin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func writeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// TestReadSecrets_FileNotEnvironment pins the secrets contract: the file
// value is used, a value present only in the environment is invisible, and
// no file at all yields an empty (non-nil) map.
func TestReadSecrets_FileNotEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LLM_API_KEY", "from-env")
	t.Setenv("ONLY_IN_ENV", "from-env")
	path := filepath.Join(dir, "x-plugin.secrets")
	writeFile(t, path, "LLM_API_KEY = from-file\n", 0o600)

	got := ReadSecrets(path)
	if got["LLM_API_KEY"] != "from-file" {
		t.Errorf("LLM_API_KEY = %q, want the file value", got["LLM_API_KEY"])
	}
	if v, ok := got["ONLY_IN_ENV"]; ok {
		t.Errorf("ONLY_IN_ENV = %q; a value set only in the environment must be ignored", v)
	}

	none := ReadSecrets(filepath.Join(dir, "absent.secrets"))
	if none == nil || len(none) != 0 {
		t.Errorf("missing file = %v, want an empty non-nil map", none)
	}
}

// TestReadSecrets_FirstExistingFileWins pins the lookup order: earlier
// paths shadow later ones entirely (no per-key merge of secrets).
func TestReadSecrets_FirstExistingFileWins(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.secrets")
	second := filepath.Join(dir, "second.secrets")
	writeFile(t, first, "A = 1\n", 0o600)
	writeFile(t, second, "A = 2\nB = 2\n", 0o600)

	got := ReadSecrets(filepath.Join(dir, "absent"), first, second)
	if got["A"] != "1" {
		t.Errorf("A = %q, want 1 from the first existing file", got["A"])
	}
	if _, ok := got["B"]; ok {
		t.Error("B leaked from a later file; secrets files must not merge")
	}
}

func TestSecretsPaths_Order(t *testing.T) {
	got := SecretsPaths("search-plugin", "/src/omni")
	if got[0] != "/etc/omni/search-plugin.secrets" {
		t.Errorf("first path = %q, want the installed file", got[0])
	}
	last := got[len(got)-2:]
	if last[0] != "configs/search-plugin.secrets" || last[1] != "../../configs/search-plugin.secrets" {
		t.Errorf("tail = %v, want the two CWD dev spellings", last)
	}
	anchored := false
	for _, p := range got {
		if p == filepath.Join("/src/omni", "configs", "search-plugin.secrets") {
			anchored = true
		}
	}
	if !anchored {
		t.Errorf("paths %v lack the --repo-dir anchored dev copy", got)
	}
}

func TestConnectConfigFrom(t *testing.T) {
	t.Setenv("OMNI_ENROLL_TOKEN", "env-token")
	t.Setenv("OMNI_ENDPOINT", "http://env.example/query")
	t.Setenv("OMNI_CA_FILE", "/env/ca.pem")
	t.Setenv("OMNI_STATE_DIR", "/env/state")

	secrets := map[string]string{"OMNI_ENROLL_TOKEN": " file-token \n"}
	cc := ConnectConfigFrom("http://ini.example/query", secrets, nil)
	if cc.Endpoint != "http://ini.example/query" || cc.EnrollToken != "file-token" {
		t.Errorf("no flags: %+v", cc)
	}
	if cc.CAFile != "" || cc.StateDir != "" {
		t.Errorf("CAFile/StateDir = %q/%q; the environment must be ignored", cc.CAFile, cc.StateDir)
	}

	cc = ConnectConfigFrom("http://ini.example/query", secrets,
		[]string{"--ca-file=/etc/ca.pem", "--state-dir", "/var/lib/p", "--endpoint=https://flag.example/query", "--unrelated"})
	if cc.Endpoint != "https://flag.example/query" {
		t.Errorf("Endpoint = %q, want the --endpoint flag to win over the ini", cc.Endpoint)
	}
	if cc.CAFile != "/etc/ca.pem" || cc.StateDir != "/var/lib/p" {
		t.Errorf("flags: CAFile/StateDir = %q/%q", cc.CAFile, cc.StateDir)
	}

	if cc := ConnectConfigFrom("e", map[string]string{}, nil); cc.EnrollToken != "" {
		t.Errorf("EnrollToken = %q with an empty secrets file", cc.EnrollToken)
	}
}

// connectServer answers /plugin/enroll and /plugin/bootstrap, counting each.
func connectServer(t *testing.T, enrolls, bootstraps *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plugin/enroll":
			enrolls.Add(1)
			var body struct{ Token string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, _ = w.Write([]byte(`{"api_key":"enrolled-key"}`))
		case "/plugin/bootstrap":
			bootstraps.Add(1)
			_, _ = w.Write([]byte(`{"api_key":"bootstrap-key"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestConnect_IgnoresEnvironment is the regression for the plan: the enrol
// token, state dir, endpoint, CA file and API key set only in the
// environment must not move Connect — it falls through to the loopback
// bootstrap against the configured endpoint.
func TestConnect_IgnoresEnvironment(t *testing.T) {
	var enrolls, bootstraps atomic.Int32
	srv := connectServer(t, &enrolls, &bootstraps)

	envState := t.TempDir()
	t.Setenv("OMNI_ENROLL_TOKEN", "env-token")
	t.Setenv("OMNI_STATE_DIR", envState)
	t.Setenv("OMNI_ENDPOINT", "http://127.0.0.1:1/query")
	t.Setenv("OMNI_CA_FILE", "/env/ca.pem")
	t.Setenv("OMNI_API_KEY", "env-key")
	t.Setenv("STATE_DIRECTORY", "")

	creds, err := Connect("p", ConnectConfigFrom(srv.URL+"/query", map[string]string{}, nil))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if creds.APIKey != "bootstrap-key" || creds.Endpoint != srv.URL+"/query" {
		t.Errorf("creds = %+v, want the bootstrap key at the configured endpoint", creds)
	}
	if creds.CAFile != "" {
		t.Errorf("CAFile = %q; OMNI_CA_FILE in the environment must be ignored", creds.CAFile)
	}
	if enrolls.Load() != 0 {
		t.Errorf("enroll requests = %d; OMNI_ENROLL_TOKEN in the environment must be ignored", enrolls.Load())
	}
	if _, err := os.Stat(filepath.Join(envState, credentialsFileName)); err == nil {
		t.Error("credentials were written to OMNI_STATE_DIR; the environment must be ignored")
	}
}

// TestConnect_TokenFromSecretsFileAndStateFromFlag proves the file/flag
// route works: the token in the secrets map enrols, and the key persists
// under --state-dir.
func TestConnect_TokenFromSecretsFileAndStateFromFlag(t *testing.T) {
	var enrolls, bootstraps atomic.Int32
	srv := connectServer(t, &enrolls, &bootstraps)
	state := t.TempDir()
	t.Setenv("STATE_DIRECTORY", "")

	cc := ConnectConfigFrom(srv.URL+"/query", map[string]string{"OMNI_ENROLL_TOKEN": "tok"},
		[]string{"--state-dir=" + state, "--ca-file=" + tlsRuleTestCAPath(t)})
	creds, err := Connect("p", cc)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if creds.APIKey != "enrolled-key" || enrolls.Load() != 1 || bootstraps.Load() != 0 {
		t.Errorf("creds %+v, enrolls %d, bootstraps %d; want one enrolment", creds, enrolls.Load(), bootstraps.Load())
	}
	if creds.CAFile != cc.CAFile {
		t.Errorf("CAFile = %q, want the --ca-file flag carried on the credentials", creds.CAFile)
	}
	if _, err := os.Stat(filepath.Join(state, credentialsFileName)); err != nil {
		t.Errorf("credentials not persisted under --state-dir: %v", err)
	}
}

// TestConnect_StateDirectoryOnlyViaPlatform pins that systemd's
// STATE_DIRECTORY is honoured (its first entry) when --state-dir is absent,
// and that an explicit --state-dir wins over it.
func TestConnect_StateDirectoryOnlyViaPlatform(t *testing.T) {
	var enrolls, bootstraps atomic.Int32
	srv := connectServer(t, &enrolls, &bootstraps)
	unit, other := t.TempDir(), t.TempDir()
	if err := writeCredentials(unit, Credentials{Endpoint: srv.URL + "/query", APIKey: "stored-key"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATE_DIRECTORY", unit+":/second/dir")

	creds, err := Connect("p", ConnectConfig{Endpoint: srv.URL + "/query"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if creds.APIKey != "stored-key" {
		t.Errorf("APIKey = %q, want the key stored under the first STATE_DIRECTORY entry", creds.APIKey)
	}

	creds, err = Connect("p", ConnectConfig{Endpoint: srv.URL + "/query", StateDir: other})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if creds.APIKey != "bootstrap-key" {
		t.Errorf("APIKey = %q, want --state-dir to win over STATE_DIRECTORY", creds.APIKey)
	}
}
