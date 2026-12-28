package main

// Group-app publish plane (plan 1035.2, step 3): a version in a group
// other than the root publishes there as a group app once OMNI_APPS_DOMAIN
// is set — its host is <group handle>.<domain>, its OAuth client is
// registered on the first publish and kept on later ones, and the reply's
// url is the app origin root. With the domain empty the Epic-1034 contract
// stands: only the main app can be published.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// groupAppRig wires an appPublisher over fakes for the group-app plane:
// the version's group is "Accounting" (handle handle), the gate admits
// write at admitPath only, and the app host is <handle>.<domain> under
// origin. admitPath is the path the gate treats as writable — the test
// publishes accounting versions through it, so admitting "system.sales"
// instead models a caller whose grant never reaches the version's group.
func groupAppRig(t *testing.T, handle, domain, origin, allowed, admitPath string) (*appPublisher, *publishDB, *liveApps, string) {
	t.Helper()
	contents := map[string]string{
		"apps/v-1/index.html": "<html>accounting</html>",
		"apps/v-2/index.html": "<html>second</html>",
	}
	keys := map[string]string{}
	for k, v := range contents {
		keys[k] = v
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := keys[r.URL.Query().Get("key")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	file := func(path, key string) appFile {
		return appFile{Path: path, StorageKey: key, Confirmed: true, SizeBytes: int64(len(contents[key]))}
	}
	db := &publishDB{
		versionGroup: "g-acct",
		files:        []appFile{file("index.html", "apps/v-1/index.html")},
		filesByVersion: map[string][]appFile{
			"v-2": {file("index.html", "apps/v-2/index.html")},
		},
		groupName:   "Accounting",
		groupHandle: handle,
	}
	gate := moduleWriteGate(
		func(_ context.Context, userID, resource, action, targetPath string) (bool, error) {
			if resource != "webapps" || action != "write" {
				t.Errorf("gate consulted with resource %q action %q, want webapps/write", resource, action)
			}
			return targetPath == admitPath, nil
		},
		func(_ context.Context, groupID string) (string, error) {
			if groupID == "g-acct" {
				return "system.accounting", nil
			}
			return "", pgx.ErrNoRows
		},
	)
	appsDir := t.TempDir()
	live := &liveApps{}
	p := &appPublisher{
		db:               db,
		gate:             gate,
		store:            &publishStore{server: srv, keys: keys},
		appsDir:          appsDir,
		origin:           origin,
		live:             live,
		log:              slog.Default(),
		appsDomain:       domain,
		allowedRedirects: allowed,
	}
	p.cleanupHook = func() {}
	return p, db, live, appsDir
}

// publishReply decodes the publish handler's reply.
func publishReply(t *testing.T, w *httptest.ResponseRecorder) struct {
	VersionID string `json:"version_id"`
	GroupID   string `json:"group_id"`
	URL       string `json:"url"`
} {
	t.Helper()
	var res struct {
		VersionID string `json:"version_id"`
		GroupID   string `json:"group_id"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("reply is not JSON: %v (%s)", err, w.Body.String())
	}
	return res
}

// TestPublishGroupApp pins the group-app happy path: the version goes
// live under the group's app host, the reply's url is that host's root,
// the first publish registers the group's OAuth client (named after the
// group, redirecting to the app origin root) and stores its id on the
// webapps row, a republish keeps the same client, serving switches to the
// staged directory, and a caller whose write grant never reaches the
// version's group is refused with 403.
func TestPublishGroupApp(t *testing.T) {
	p, db, live, appsDir := groupAppRig(t, "accounting", "example.test",
		"https://app.example.test", "", "system.accounting")

	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	res := publishReply(t, w)
	if res.VersionID != "v-1" || res.GroupID != "g-acct" {
		t.Errorf("reply = %+v, want v-1 / g-acct", res)
	}
	if res.URL != "https://accounting.example.test/" {
		t.Errorf("url = %q, want the app origin root", res.URL)
	}

	// The first publish registered the group app's OAuth client.
	clientID := ""
	var clientName string
	var clientURIs string
	inserts := 0
	for i, stmt := range db.stmts {
		if !strings.Contains(stmt, "INSERT INTO oauthclients") {
			continue
		}
		inserts++
		clientID, _ = db.args[i][0].(string)
		clientName, _ = db.args[i][1].(string)
		if uris, ok := db.args[i][2].([]byte); ok {
			clientURIs = string(uris)
		}
	}
	if inserts != 1 {
		t.Fatalf("oauthclients inserts = %d, want 1", inserts)
	}
	if clientName != "Accounting app" {
		t.Errorf("client name = %q, want %q", clientName, "Accounting app")
	}
	if clientURIs != `["https://accounting.example.test/"]` {
		t.Errorf("client redirect_uris = %s, want the app origin root", clientURIs)
	}
	if clientID == "" {
		t.Error("client_id is empty")
	}

	// The transaction upserted the live pointer carrying that client id.
	if db.tx == nil || !db.tx.committed {
		t.Fatalf("publish did not commit (tx = %+v)", db.tx)
	}
	upserted := false
	for i, stmt := range db.tx.stmts {
		if !strings.Contains(stmt, "INSERT INTO webapps") {
			continue
		}
		upserted = true
		if len(db.tx.args[i]) < 3 || db.tx.args[i][2] != clientID {
			t.Errorf("webapps upsert client_id = %v, want %q", db.tx.args[i], clientID)
		}
	}
	if !upserted {
		t.Errorf("transaction does not upsert the live pointer: %v", db.tx.stmts)
	}

	// The client registration rides the publish transaction: a publish
	// that rolls back leaves no registered client behind.
	ridesTx := false
	for _, stmt := range db.tx.stmts {
		if strings.Contains(stmt, "INSERT INTO oauthclients") {
			ridesTx = true
		}
	}
	if !ridesTx {
		t.Errorf("the client registration does not ride the publish transaction: %v", db.tx.stmts)
	}

	// Serving switched to the staged directory, per group.
	if dir := live.GroupDir("g-acct"); dir != filepath.Join(appsDir, "v-1") {
		t.Errorf("live dir for g-acct = %q, want %q", dir, filepath.Join(appsDir, "v-1"))
	}

	// A republish of another version keeps the same client: no second
	// registration, and the upsert still carries the stored id.
	w = publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-2"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("republish status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if res := publishReply(t, w); res.URL != "https://accounting.example.test/" {
		t.Errorf("republish url = %q, want the app origin root", res.URL)
	}
	inserts = 0
	for _, stmt := range db.stmts {
		if strings.Contains(stmt, "INSERT INTO oauthclients") {
			inserts++
		}
	}
	if inserts != 1 {
		t.Errorf("republish registered another OAuth client (inserts = %d, want 1)", inserts)
	}
	for i, stmt := range db.tx.stmts {
		if strings.Contains(stmt, "INSERT INTO webapps") && i == len(db.tx.stmts)-2 {
			if len(db.tx.args[i]) < 3 || db.tx.args[i][2] != clientID {
				t.Errorf("republish upsert client_id = %v, want the stored %q", db.tx.args[i], clientID)
			}
		}
	}

	// A caller whose write grant reaches only sales is refused: the grant
	// never reaches the version's group, so nothing stages and nothing
	// registers.
	p2, db2, live2, _ := groupAppRig(t, "accounting", "example.test",
		"https://app.example.test", "", "system.sales")
	w = publishRequest(t, appPublishHandler(p2), "u-2", `{"version_id":"v-1"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("sales-only caller status = %d, want 403: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "no write grant reaching the version's group") {
		t.Errorf("body = %s, want the grant refusal", w.Body.String())
	}
	for _, stmt := range db2.stmts {
		if strings.Contains(stmt, "INSERT INTO oauthclients") {
			t.Errorf("refused publish registered an OAuth client: %s", stmt)
		}
	}
	if dirs := live2.GroupDirs(); len(dirs) != 0 {
		t.Errorf("group dirs = %v, want none", dirs)
	}
}

// TestPublishGroupAppCommitFailure: a publish whose transaction fails to
// commit reports failure and rolls back — the client registration rides
// the transaction, so nothing is registered — and leaves serving
// untouched.
func TestPublishGroupAppCommitFailure(t *testing.T) {
	p, db, live, _ := groupAppRig(t, "accounting", "example.test",
		"https://app.example.test", "", "system.accounting")
	db.failCommit = true

	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
	}
	if db.tx == nil || db.tx.committed || !db.tx.rolledBack {
		t.Errorf("tx = %+v, want rolled back and not committed", db.tx)
	}
	if dir := live.GroupDir("g-acct"); dir != "" {
		t.Errorf("live dir for g-acct = %q, want serving untouched", dir)
	}
}

// TestPublishGroupAppRefusals pins the group-app host refusals, each a
// 400 naming the reason, each refused before anything stages or
// registers: the group has no handle, the handle is not a valid DNS
// label, the app host equals the public origin's host, or the app host
// equals a host of OAUTH_ALLOWED_REDIRECTS.
func TestPublishGroupAppRefusals(t *testing.T) {
	cases := []struct {
		name    string
		handle  string
		domain  string
		origin  string
		allowed string
		want    string
	}{
		{"no handle", "", "example.test", "https://app.example.test", "", "has no handle"},
		{"not a DNS label", "Accounting!", "example.test", "https://app.example.test", "", "not a valid DNS label"},
		{"equals the public host", "app", "example.test", "https://app.example.test", "", "equals the public origin's host"},
		{"equals a redirect host", "shop", "example.test", "https://app.example.test", "https://shop.example.test/cb", "OAUTH_ALLOWED_REDIRECTS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, db, live, _ := groupAppRig(t, tc.handle, tc.domain, tc.origin, tc.allowed, "system.accounting")
			w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.want) {
				t.Errorf("body = %s, want it to name %q", w.Body.String(), tc.want)
			}
			if dirs := live.GroupDirs(); len(dirs) != 0 {
				t.Errorf("group dirs = %v, want none", dirs)
			}
			for _, stmt := range db.stmts {
				if strings.Contains(stmt, "INSERT INTO oauthclients") {
					t.Errorf("refused publish registered an OAuth client: %s", stmt)
				}
			}
		})
	}
}

// TestAppsDomainOff pins the Epic-1034 contract while OMNI_APPS_DOMAIN is
// empty: publishing to a non-root group is refused exactly as before —
// the main app is unaffected — and no group app exists. Step 4 adds the
// routing half: with the domain empty, requests with any Host header
// reach the main mux.
func TestAppsDomainOff(t *testing.T) {
	p, db, live, _ := groupAppRig(t, "accounting", "", "https://app.example.test", "", "system.accounting")
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "only the main app can be published") {
		t.Errorf("body = %s, want the Epic-1034 refusal", w.Body.String())
	}
	for _, stmt := range db.stmts {
		if strings.Contains(stmt, "INSERT INTO oauthclients") {
			t.Errorf("domain-off publish registered an OAuth client: %s", stmt)
		}
	}
	if dirs := live.GroupDirs(); len(dirs) != 0 {
		t.Errorf("group dirs = %v, want none", dirs)
	}

	// The root group's app publishes exactly as it did in Epic 1034.
	pr, _, _, _ := publishRig(t, true)
	w = publishRequest(t, appPublishHandler(pr), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("root publish status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if res := publishReply(t, w); res.URL != "https://app.example.test/" {
		t.Errorf("root url = %q, want the origin root", res.URL)
	}
}
