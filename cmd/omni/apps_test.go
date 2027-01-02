package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/storage"
)

// --- fakes ----------------------------------------------------------------

// publishDB is a fake appPublishDB: the version lookup resolves to
// versionGroup (empty reports no rows), the file query streams files,
// Begin hands out a recording transaction, and auditAdmin's insert
// resolves with a canned id. Everything is recorded.
type publishDB struct {
	versionGroup   string
	liveVersionID  string
	files          []appFile
	filesByVersion map[string][]appFile

	// The group-app plane's answers: the version's group name and
	// handle (groupIdentity), and the client_id stored on the webapps
	// row (appClient's SELECT; the fake's oauthclients insert sets it,
	// standing in for commitPublish storing it).
	groupName   string
	groupHandle string
	clientID    string

	stmts []string
	args  [][]any
	tx    *publishTx
	// failCommit makes the transaction Begin hands out refuse its
	// commit, standing in for a database that rejects the publish.
	failCommit bool

	// The cleanup's answers: the versions and live pointers it reads,
	// and the file rows keyed by version id.
	versions     []appVersionInfo
	liveByGroup  map[string]string
	fileRows     map[string][]appFileRow
	failVersions bool
	failLive     bool
}

func (d *publishDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	d.stmts = append(d.stmts, sql)
	d.args = append(d.args, args)
	switch {
	case strings.Contains(sql, "INTO auditevents"):
		return adminFakeRow{}
	case strings.Contains(sql, "FROM webappversions"):
		if d.versionGroup == "" {
			return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
		}
		g := d.versionGroup
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = g
			return nil
		}}
	case strings.Contains(sql, "coalesce(handle, '')"):
		name, handle := d.groupName, d.groupHandle
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = name
			*dest[1].(*string) = handle
			return nil
		}}
	case strings.Contains(sql, "SELECT client_id FROM webapps"):
		if d.clientID == "" {
			return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
		}
		v := d.clientID
		return fakeRow{scan: func(dest ...any) error {
			*(dest[0].(**string)) = &v
			return nil
		}}
	case strings.Contains(sql, "FROM webapps"):
		if d.liveVersionID == "" {
			return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
		}
		v := d.liveVersionID
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = v
			return nil
		}}
	}
	return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
}

func (d *publishDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	d.stmts = append(d.stmts, sql)
	d.args = append(d.args, args)
	if strings.Contains(sql, "FROM webappversions") && strings.Contains(sql, "created_at") {
		if d.failVersions {
			return nil, fmt.Errorf("versions lookup failed")
		}
		return &appVersionRows{versions: d.versions}, nil
	}
	if strings.Contains(sql, "FROM webapps") && strings.Contains(sql, "live_version_id IS NOT NULL") {
		if d.failLive {
			return nil, fmt.Errorf("live pointer lookup failed")
		}
		return &liveRows{live: d.liveByGroup}, nil
	}
	if strings.Contains(sql, "FROM webappfiles") && strings.Contains(sql, "id::text") {
		if d.fileRows != nil {
			if vid, ok := args[0].(string); ok {
				return &fileIDRows{rows: d.fileRows[vid]}, nil
			}
		}
		return &fileIDRows{}, nil
	}
	if strings.Contains(sql, "FROM webappfiles") {
		files := d.files
		if d.filesByVersion != nil {
			if vid, ok := args[0].(string); ok {
				if fs, found := d.filesByVersion[vid]; found {
					files = fs
				}
			}
		}
		return &publishRows{files: files}, nil
	}
	return nil, pgx.ErrNoRows
}

// appVersionRows streams the cleanup's version rows.
type appVersionRows struct {
	versions []appVersionInfo
	i        int
}

func (r *appVersionRows) Close()                        {}
func (r *appVersionRows) Err() error                    { return nil }
func (r *appVersionRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *appVersionRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *appVersionRows) RawValues() [][]byte    { return nil }
func (r *appVersionRows) Values() ([]any, error) { return nil, nil }
func (r *appVersionRows) Conn() *pgx.Conn        { return nil }
func (r *appVersionRows) Next() bool {
	if r.i >= len(r.versions) {
		return false
	}
	r.i++
	return true
}

func (r *appVersionRows) Scan(dest ...any) error {
	v := r.versions[r.i-1]
	*dest[0].(*string) = v.ID
	*dest[1].(*string) = v.GroupID
	*dest[2].(*string) = v.Label
	*dest[3].(*time.Time) = v.CreatedAt
	var pub sql.NullTime
	if !v.PublishedAt.IsZero() {
		pub = sql.NullTime{Time: v.PublishedAt, Valid: true}
	}
	*dest[4].(*sql.NullTime) = pub
	return nil
}

// liveRows streams the cleanup's live-pointer rows.
type liveRows struct {
	live map[string]string
	keys []string
	i    int
}

func (r *liveRows) Close()                        {}
func (r *liveRows) Err() error                    { return nil }
func (r *liveRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *liveRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *liveRows) RawValues() [][]byte    { return nil }
func (r *liveRows) Values() ([]any, error) { return nil, nil }
func (r *liveRows) Conn() *pgx.Conn        { return nil }
func (r *liveRows) Next() bool {
	if r.keys == nil {
		for k := range r.live {
			r.keys = append(r.keys, k)
		}
		sort.Strings(r.keys)
	}
	if r.i >= len(r.keys) {
		return false
	}
	r.i++
	return true
}

func (r *liveRows) Scan(dest ...any) error {
	k := r.keys[r.i-1]
	*dest[0].(*string) = k
	*dest[1].(*string) = r.live[k]
	return nil
}

// fileIDRows streams the cleanup's webappfiles id/key rows.
type fileIDRows struct {
	rows []appFileRow
	i    int
}

func (r *fileIDRows) Close()                        {}
func (r *fileIDRows) Err() error                    { return nil }
func (r *fileIDRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *fileIDRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *fileIDRows) RawValues() [][]byte    { return nil }
func (r *fileIDRows) Values() ([]any, error) { return nil, nil }
func (r *fileIDRows) Conn() *pgx.Conn        { return nil }
func (r *fileIDRows) Next() bool {
	if r.i >= len(r.rows) {
		return false
	}
	r.i++
	return true
}

func (r *fileIDRows) Scan(dest ...any) error {
	row := r.rows[r.i-1]
	*dest[0].(*string) = row.ID
	*dest[1].(*string) = row.StorageKey
	return nil
}

func (d *publishDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	d.stmts = append(d.stmts, sql)
	d.args = append(d.args, args)
	if strings.Contains(sql, "DELETE FROM webappfiles") {
		if id, ok := args[0].(string); ok {
			for vid, rows := range d.fileRows {
				kept := rows[:0]
				for _, r := range rows {
					if r.ID != id {
						kept = append(kept, r)
					}
				}
				d.fileRows[vid] = kept
			}
		}
	}
	if strings.Contains(sql, "INSERT INTO oauthclients") {
		if id, ok := args[0].(string); ok {
			d.clientID = id
		}
	}
	return pgconn.CommandTag{}, nil
}

func (d *publishDB) Begin(context.Context) (pgx.Tx, error) {
	d.tx = &publishTx{db: d, failCommit: d.failCommit}
	return d.tx, nil
}

// publishTx is a fake pgx.Tx: the publish statements are recorded,
// commit and rollback are observed. Methods the route never calls stay
// on the nil embed.
type publishTx struct {
	pgx.Tx
	db         *publishDB
	stmts      []string
	args       [][]any
	committed  bool
	rolledBack bool
	failCommit bool
}

func (t *publishTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return t.db.QueryRow(ctx, sql, args...)
}

func (t *publishTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.stmts = append(t.stmts, sql)
	t.args = append(t.args, args)
	if strings.Contains(sql, "INSERT INTO oauthclients") {
		// The client registration rides the publish transaction; the pool
		// records it as it would, so db.clientID answers the next
		// publish's lookup.
		return t.db.Exec(ctx, sql, args...)
	}
	return pgconn.CommandTag{}, nil
}

func (t *publishTx) Commit(context.Context) error {
	if t.failCommit {
		return fmt.Errorf("commit failed")
	}
	t.committed = true
	return nil
}

func (t *publishTx) Rollback(context.Context) error {
	if !t.committed {
		t.rolledBack = true
	}
	return nil
}

// publishRows is a fake pgx.Rows over canned file rows.
type publishRows struct {
	files []appFile
	i     int
}

func (r *publishRows) Close()                        {}
func (r *publishRows) Err() error                    { return nil }
func (r *publishRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *publishRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *publishRows) RawValues() [][]byte    { return nil }
func (r *publishRows) Values() ([]any, error) { return nil, nil }
func (r *publishRows) Conn() *pgx.Conn        { return nil }

func (r *publishRows) Next() bool {
	if r.i >= len(r.files) {
		return false
	}
	r.i++
	return true
}

func (r *publishRows) Scan(dest ...any) error {
	f := r.files[r.i-1]
	*dest[0].(*string) = f.Path
	*dest[1].(*string) = f.StorageKey
	*dest[2].(*bool) = f.Confirmed
	*dest[3].(*int64) = f.SizeBytes
	return nil
}

// publishStore is a fake storage.Storage serving canned bytes: every
// PresignedDownload answers with a URL on a test server that streams
// the key's body.
type publishStore struct {
	storage.Storage
	server    *httptest.Server
	keys      map[string]string
	downloads int
}

func (s *publishStore) PresignedDownload(_ context.Context, key string, _ time.Duration) (storage.PresignedURL, error) {
	if _, ok := s.keys[key]; !ok {
		return storage.PresignedURL{}, fmt.Errorf("unknown key %q", key)
	}
	s.downloads++
	return storage.PresignedURL{
		URL:    s.server.URL + "/bytes?key=" + url.QueryEscape(key),
		Method: "GET",
	}, nil
}

// --- rig ------------------------------------------------------------------

// publishRig wires an appPublisher over fakes: two root-group versions
// whose confirmed files the fake bucket serves (v-1 is the default file
// set, v-2 lives in filesByVersion), a gate that admits the caller when
// admit, and a live holder to watch.
func publishRig(t *testing.T, admit bool) (*appPublisher, *publishDB, *liveApps, string) {
	t.Helper()
	contents := map[string]string{
		"apps/v-1/index.html":    "<html>index</html>",
		"apps/v-1/assets/app.js": "console.log(1)",
		"apps/v-2/index.html":    "<html>second</html>",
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
		versionGroup: "g-root",
		files: []appFile{
			file("index.html", "apps/v-1/index.html"),
			file("assets/app.js", "apps/v-1/assets/app.js"),
		},
		filesByVersion: map[string][]appFile{
			"v-2": {file("index.html", "apps/v-2/index.html")},
		},
	}
	gate := moduleWriteGate(
		func(_ context.Context, userID, resource, action, targetPath string) (bool, error) {
			if resource != "webapps" || action != "write" {
				t.Errorf("gate consulted with resource %q action %q, want webapps/write", resource, action)
			}
			return admit, nil
		},
		func(_ context.Context, groupID string) (string, error) {
			switch groupID {
			case "g-root":
				return rootGroupPath, nil
			case "g-acme":
				return "system.acme", nil
			}
			return "", pgx.ErrNoRows
		},
	)
	appsDir := t.TempDir()
	live := &liveApps{}
	p := &appPublisher{
		db:      db,
		gate:    gate,
		store:   &publishStore{server: srv, keys: keys},
		appsDir: appsDir,
		origin:  "https://app.example.test",
		live:    live,
		log:     slog.Default(),
	}
	p.cleanupHook = func() {}
	return p, db, live, appsDir
}

func publishRequest(t *testing.T, h http.Handler, userID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/apps/publish", strings.NewReader(body))
	if userID != "" {
		req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: userID, Kind: "human"}))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// --- tests ----------------------------------------------------------------

// TestPublishAppGoesLive pins the happy path end to end: the reply
// shape, the transaction (live pointer upsert + published_at stamp),
// the bytes on disk under appsDir/<version_id>, serving switched to
// that directory (GET / returns the published index.html from the same
// running handler), the app.publish trail row naming the version, a
// second publish switching "/" to the new version, and republishing
// the first version rolling back.
func TestPublishAppGoesLive(t *testing.T) {
	p, db, live, appsDir := publishRig(t, true)
	serving := mainAppHandler(live, "", "https://app.example.test", nil)
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		serving.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		return w
	}

	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var res struct {
		VersionID string `json:"version_id"`
		GroupID   string `json:"group_id"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("reply is not JSON: %v (%s)", err, w.Body.String())
	}
	if res.VersionID != "v-1" || res.GroupID != "g-root" || res.URL != "https://app.example.test/" {
		t.Errorf("reply = %+v, want v-1 / g-root / the origin root", res)
	}

	if db.tx == nil || !db.tx.committed {
		t.Fatalf("publish did not commit (tx = %+v)", db.tx)
	}
	joined := strings.Join(db.tx.stmts, "\n")
	if !strings.Contains(joined, "INSERT INTO webapps") || !strings.Contains(joined, "live_version_id") {
		t.Errorf("transaction does not upsert the live pointer: %s", joined)
	}
	if !strings.Contains(joined, "UPDATE webappversions SET published_at") {
		t.Errorf("transaction does not stamp published_at: %s", joined)
	}

	dir := filepath.Join(appsDir, "v-1")
	if live.Dir() != dir {
		t.Errorf("live dir = %q, want %q", live.Dir(), dir)
	}
	for path, want := range map[string]string{
		"index.html":    "<html>index</html>",
		"assets/app.js": "console.log(1)",
	} {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
		if err != nil {
			t.Errorf("read %s: %v", path, err)
			continue
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}

	found := false
	for i, sql := range db.stmts {
		if !strings.Contains(sql, "INTO auditevents") {
			continue
		}
		found = true
		args := db.args[i]
		if len(args) < 8 || args[3] != "app.publish" || args[4] != "webapps" {
			t.Errorf("audit row args = %v, want action app.publish on webapps", args)
		}
		if msg, _ := args[7].(string); !strings.Contains(msg, "v-1") {
			t.Errorf("audit message = %q, want the version id named", msg)
		}
	}
	if !found {
		t.Error("no auditevents insert recorded")
	}

	if gw := get(); gw.Code != http.StatusOK || gw.Body.String() != "<html>index</html>" {
		t.Errorf("GET / after publish: status = %d body = %q, want the published index.html",
			gw.Code, gw.Body.String())
	}

	// A second version goes live and "/" switches to it.
	w = publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-2"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second publish status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if live.Dir() != filepath.Join(appsDir, "v-2") {
		t.Errorf("live dir after second publish = %q, want the v-2 directory", live.Dir())
	}
	if gw := get(); gw.Code != http.StatusOK || gw.Body.String() != "<html>second</html>" {
		t.Errorf("GET / after second publish: status = %d body = %q, want the second version's index.html",
			gw.Code, gw.Body.String())
	}

	// Republishing the first version is the rollback: "/" switches back.
	w = publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("rollback publish status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if live.Dir() != dir {
		t.Errorf("live dir after rollback = %q, want the v-1 directory", live.Dir())
	}
	if gw := get(); gw.Code != http.StatusOK || gw.Body.String() != "<html>index</html>" {
		t.Errorf("GET / after rollback: status = %d body = %q, want the first version's index.html",
			gw.Code, gw.Body.String())
	}
}

// TestPublishAppRefusesWithoutWrite: a caller without write on webapps
// reaching the version's group is refused 403 — nothing commits,
// nothing switches, and no file is written under OMNI_APPS_DIR.
func TestPublishAppRefusesWithoutWrite(t *testing.T) {
	p, db, live, appsDir := publishRig(t, false)
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", w.Code, w.Body.String())
	}
	if db.tx != nil {
		t.Error("a refused publish must not open a transaction")
	}
	if live.Dir() != "" {
		t.Errorf("a refused publish must not switch serving, live = %q", live.Dir())
	}
	for _, sql := range db.stmts {
		if strings.Contains(sql, "INTO auditevents") {
			t.Error("a refused publish must not change any row, found an auditevents insert")
			break
		}
	}
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("a refused publish must write no file under OMNI_APPS_DIR, found %d entries", len(entries))
	}
}

// TestPublishAppRefusesNonRootGroup: a version outside the root group
// cannot be published — only the main app can be published.
func TestPublishAppRefusesNonRootGroup(t *testing.T) {
	p, db, live, _ := publishRig(t, true)
	db.versionGroup = "g-acme"
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-9"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "only the main app can be published") {
		t.Errorf("message = %q, want the root-group refusal", w.Body.String())
	}
	if live.Dir() != "" {
		t.Error("a refused publish must not switch serving")
	}
}

// TestPublishAppRefusesUnknownVersion: the version lookup runs before
// the gate, so an unknown version is 404.
func TestPublishAppRefusesUnknownVersion(t *testing.T) {
	p, db, _, _ := publishRig(t, true)
	db.versionGroup = ""
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-none"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// TestPublishAppRefusesUnsafePath: a file set whose paths could escape
// the version directory or collide is refused 400, and the message
// names the offending path.
func TestPublishAppRefusesUnsafePath(t *testing.T) {
	cases := []struct {
		why   string
		paths []string
	}{
		{"parent traversal", []string{"index.html", "../x"}},
		{"absolute path", []string{"index.html", "/abs"}},
		{"embedded traversal", []string{"index.html", "a/../b"}},
		{"backslash", []string{"index.html", `a\b`}},
		{"empty path", []string{"index.html", ""}},
		{"duplicate paths", []string{"index.html", "index.html"}},
	}
	for _, c := range cases {
		t.Run(c.why, func(t *testing.T) {
			p, db, live, appsDir := publishRig(t, true)
			db.files = nil
			for _, path := range c.paths {
				db.files = append(db.files, appFile{Path: path, StorageKey: "k-" + path, Confirmed: true})
			}
			w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
			}
			var res struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatalf("reply is not JSON: %v (%s)", err, w.Body.String())
			}
			offender := c.paths[len(c.paths)-1]
			if !strings.Contains(res.Error, fmt.Sprintf("%q", offender)) {
				t.Errorf("message = %q, want it to name %q", res.Error, offender)
			}
			if live.Dir() != "" {
				t.Error("a refused publish must not switch serving")
			}
			// Nothing is written outside <OMNI_APPS_DIR>/<version id>/
			// and nothing is left inside it: no staging directory, no
			// version directory, no stray file anywhere under appsDir.
			entries, err := os.ReadDir(appsDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				names := make([]string, len(entries))
				for i, e := range entries {
					names[i] = e.Name()
				}
				t.Errorf("a refused publish must leave OMNI_APPS_DIR untouched, found %v", names)
			}
		})
	}
}

// TestPublishAppRefusesIncompleteVersion: a version whose files have
// not finished uploading, or that has no index.html, cannot go live.
func TestPublishAppRefusesIncompleteVersion(t *testing.T) {
	t.Run("unconfirmed file", func(t *testing.T) {
		p, db, live, _ := publishRig(t, true)
		db.files = []appFile{
			{Path: "index.html", StorageKey: "apps/v-1/index.html", Confirmed: true},
			{Path: "assets/app.js", StorageKey: "apps/v-1/assets/app.js", Confirmed: false},
		}
		w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "assets/app.js") {
			t.Errorf("message = %q, want it to name the unconfirmed path", w.Body.String())
		}
		if live.Dir() != "" {
			t.Error("a refused publish must not switch serving")
		}
	})
	t.Run("missing index.html", func(t *testing.T) {
		p, db, _, _ := publishRig(t, true)
		db.files = []appFile{
			{Path: "assets/app.js", StorageKey: "apps/v-1/assets/app.js", Confirmed: true},
		}
		w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "index.html") {
			t.Errorf("message = %q, want it to name the missing entry document", w.Body.String())
		}
	})
	t.Run("no files at all", func(t *testing.T) {
		p, db, _, _ := publishRig(t, true)
		db.files = nil
		w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
		}
	})
}

// TestPublishAppDisabledWithoutAppsDir: an empty OMNI_APPS_DIR disables
// publishing — the route answers 503 and says so.
func TestPublishAppDisabledWithoutAppsDir(t *testing.T) {
	p, _, live, _ := publishRig(t, true)
	p.appsDir = ""
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "OMNI_APPS_DIR") {
		t.Errorf("message = %q, want it to name the setting", w.Body.String())
	}
	if live.Dir() != "" {
		t.Error("a disabled publish must not switch serving")
	}
}

// TestMainAppFallsBackToWebappDir: "/" serves the live published
// directory once a publish has flipped the pointer; until then the
// OMNI_WEBAPP_DIR static directory; with neither, 404.
func TestMainAppFallsBackToWebappDir(t *testing.T) {
	webDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("static"), 0o644); err != nil {
		t.Fatal(err)
	}
	liveDir := filepath.Join(t.TempDir(), "v-1")
	if err := os.MkdirAll(liveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveDir, "index.html"), []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}

	live := &liveApps{}
	h := mainAppHandler(live, webDir, "https://app.example.test", nil)

	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		return w
	}

	if w := get(); w.Code != http.StatusOK || w.Body.String() != "static" {
		t.Errorf("before publish: status = %d body = %q, want 200 / static", w.Code, w.Body.String())
	}

	live.Set(liveDir)
	if w := get(); w.Code != http.StatusOK || w.Body.String() != "live" {
		t.Errorf("after publish: status = %d body = %q, want 200 / live", w.Code, w.Body.String())
	}

	empty := mainAppHandler(&liveApps{}, "", "https://app.example.test", nil)
	w := httptest.NewRecorder()
	empty.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("nothing configured: status = %d, want 404", w.Code)
	}
}

// captureHandler collects log records as "message key=value ..." strings
// so a test can assert what was logged.
type captureHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	var sb strings.Builder
	sb.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		sb.WriteString(" " + a.Key + "=" + a.Value.String())
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.msgs = append(h.msgs, sb.String())
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) snapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.msgs...)
}

// TestBootRestoresLiveApp: a restart flips serving back to the live
// published version's staged directory when it is still on disk. When
// the directory is gone the restore re-fetches the version's files from
// storage — in the background, so the server answers requests on the
// OMNI_WEBAPP_DIR fallback until the re-fetch lands, and serves the
// version once it has. A failed re-fetch is logged with the version id
// (retried on the next boot) and leaves the fallback in place; a NULL
// pointer or an empty OMNI_APPS_DIR likewise leaves serving alone.
func TestBootRestoresLiveApp(t *testing.T) {
	t.Run("live version still staged", func(t *testing.T) {
		base := t.TempDir()
		versionDir := filepath.Join(base, "v-1")
		if err := os.MkdirAll(versionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		db := &publishDB{liveVersionID: "v-1"}
		live := &liveApps{}
		restoreLiveApp(context.Background(), db, live, base, nil, slog.Default(), nil, "")
		if live.Dir() != versionDir {
			t.Errorf("live dir = %q, want %q", live.Dir(), versionDir)
		}
	})

	t.Run("missing directory re-fetched from storage", func(t *testing.T) {
		// A fresh server has no OMNI_APPS_DIR yet: staging creates it.
		base := filepath.Join(t.TempDir(), "apps")
		body := "<html>refetched</html>"
		release := make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("key") != "apps/v-gone/index.html" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			<-release
			_, _ = w.Write([]byte(body))
		}))
		store := &publishStore{server: srv, keys: map[string]string{"apps/v-gone/index.html": body}}
		db := &publishDB{
			liveVersionID: "v-gone",
			files: []appFile{
				{Path: "index.html", StorageKey: "apps/v-gone/index.html", Confirmed: true, SizeBytes: int64(len(body))},
			},
		}
		webDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("fallback"), 0o644); err != nil {
			t.Fatal(err)
		}
		live := &liveApps{}
		h := mainAppHandler(live, webDir, "https://app.example.test", nil)
		get := func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
			return w
		}

		done := make(chan struct{})
		go func() {
			restoreLiveApp(context.Background(), db, live, base, store, slog.Default(), nil, "")
			close(done)
		}()
		t.Cleanup(func() {
			unblock()
			<-done
			srv.Close()
		})

		// The server answers while the re-fetch is still in flight:
		// serving stays on the OMNI_WEBAPP_DIR fallback.
		if w := get(); w.Code != http.StatusOK || w.Body.String() != "fallback" {
			t.Errorf("during restore: status = %d body = %q, want the OMNI_WEBAPP_DIR fallback",
				w.Code, w.Body.String())
		}

		// Once the background re-fetch completes, the version is served
		// and staged under OMNI_APPS_DIR.
		unblock()
		<-done
		if w := get(); w.Code != http.StatusOK || w.Body.String() != body {
			t.Errorf("after restore: status = %d body = %q, want the re-fetched version",
				w.Code, w.Body.String())
		}
		want := filepath.Join(base, "v-gone")
		if live.Dir() != want {
			t.Errorf("live dir = %q, want %q", live.Dir(), want)
		}
		got, err := os.ReadFile(filepath.Join(want, "index.html"))
		if err != nil {
			t.Fatalf("read the re-fetched index.html: %v", err)
		}
		if string(got) != body {
			t.Errorf("re-fetched index.html = %q, want %q", got, body)
		}
	})

	t.Run("failed re-fetch is logged with the version id", func(t *testing.T) {
		base := t.TempDir()
		db := &publishDB{
			liveVersionID: "v-gone",
			files: []appFile{
				{Path: "index.html", StorageKey: "apps/v-gone/index.html", Confirmed: true, SizeBytes: 5},
			},
		}
		// Every key is unknown, so the download fails.
		store := &publishStore{keys: map[string]string{}}
		live := &liveApps{}
		h := &captureHandler{}
		restoreLiveApp(context.Background(), db, live, base, store, slog.New(h), nil, "")
		if live.Dir() != "" {
			t.Errorf("a failed re-fetch must leave the fallback, live = %q", live.Dir())
		}
		named := false
		for _, m := range h.snapshot() {
			if strings.Contains(m, "v-gone") {
				named = true
			}
		}
		if !named {
			t.Errorf("no log line names the version id: %v", h.snapshot())
		}
	})

	t.Run("no live pointer", func(t *testing.T) {
		base := t.TempDir()
		db := &publishDB{}
		live := &liveApps{}
		restoreLiveApp(context.Background(), db, live, base, nil, slog.Default(), nil, "")
		if live.Dir() != "" {
			t.Errorf("a NULL pointer must leave the fallback, live = %q", live.Dir())
		}
	})

	t.Run("publishing disabled", func(t *testing.T) {
		db := &publishDB{liveVersionID: "v-1"}
		live := &liveApps{}
		restoreLiveApp(context.Background(), db, live, "", nil, slog.Default(), nil, "")
		if live.Dir() != "" {
			t.Errorf("an empty OMNI_APPS_DIR must not restore, live = %q", live.Dir())
		}
		if len(db.stmts) != 0 {
			t.Errorf("a disabled restore must not query, stmts = %v", db.stmts)
		}
	})
}
