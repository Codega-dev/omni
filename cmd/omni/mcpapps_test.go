package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/gqlerrors"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

// appsEngine is a fake engine for the app tools: groups, the version and file
// rows the tools write or read, and the provenance each call carried. Rows
// the tools must write through the engine exist only here, so a refused call
// leaves versions and uploads empty.
type appsEngine struct {
	groups   map[string]string // handle → id
	versions []map[string]any  // createWebAppVersions inputs
	uploads  []map[string]any  // requestUploadWebAppFiles inputs
	rows     map[string][]*appsFileRow
	missing  map[string]bool // path → its bytes never landed
	db       *publishDB      // confirm marks the file confirmed here too

	users     []string // the caller each call ran as
	sources   []string // the audit source each call carried
	messages  []string // the audit message each call carried
	confirmed []string // ids confirmed
}

type appsFileRow struct {
	id, path  string
	confirmed bool
}

func newAppsEngine() *appsEngine {
	return &appsEngine{
		groups:  map[string]string{"acme": "g-acme"},
		rows:    map[string][]*appsFileRow{},
		missing: map[string]bool{},
	}
}

func (e *appsEngine) exec(ctx context.Context, q string, vars map[string]any) *graphql.Result {
	if u, ok := auth.UserFromContext(ctx); ok {
		e.users = append(e.users, u.ID)
	}
	_, src, msg := engine.AuditProvenance(ctx)
	e.sources = append(e.sources, src)
	e.messages = append(e.messages, msg)
	fail := func(m string) *graphql.Result {
		return &graphql.Result{Errors: gqlerrors.FormattedErrors{{Message: m}}}
	}
	data := func(k string, v any) *graphql.Result {
		return &graphql.Result{Data: map[string]any{k: v}}
	}
	switch {
	case strings.Contains(q, `groups(filter: {kind`):
		return data("groups", []any{
			map[string]any{"id": "g-other", "path": "system.other"},
			map[string]any{"id": "g-root", "path": rootGroupPath},
		})
	case strings.Contains(q, `groups(filter: {handle`):
		h, _ := vars["h"].(string)
		if id, ok := e.groups[h]; ok {
			return data("groups", []any{map[string]any{"id": id}})
		}
		return data("groups", []any{})
	case strings.Contains(q, "createWebAppVersions"):
		in := vars["input"].(map[string]any)
		e.versions = append(e.versions, in)
		return data("createWebAppVersions", map[string]any{"id": "v-new"})
	case strings.Contains(q, "requestUploadWebAppFiles"):
		in := vars["input"].(map[string]any)
		e.uploads = append(e.uploads, in)
		p, _ := in["path"].(string)
		return data("requestUploadWebAppFiles", map[string]any{
			"id":           "f-" + strconv.Itoa(len(e.uploads)),
			"presignedURL": "https://bucket.test/apps/v-new/" + p + "?sig=abc",
			"method":       "PUT",
			"headers":      []any{map[string]any{"name": "Content-Type", "value": in["mimeType"]}},
			"expiresAt":    "2026-12-22T20:00:00Z",
		})
	case strings.Contains(q, "webAppFiles(filter"):
		var out []any
		for vid, rows := range e.rows {
			if !strings.Contains(q, strconv.Quote(vid)) {
				continue
			}
			for _, r := range rows {
				var at any
				if r.confirmed {
					at = "2026-12-22T19:00:00Z"
				}
				out = append(out, map[string]any{"id": r.id, "path": r.path, "confirmedAt": at})
			}
		}
		return data("webAppFiles", out)
	case strings.Contains(q, "confirmUploadWebAppFiles"):
		id, _ := vars["id"].(string)
		for _, rows := range e.rows {
			for _, r := range rows {
				if r.id != id {
					continue
				}
				if e.missing[r.path] {
					return fail("the object was not found in storage")
				}
				r.confirmed = true
				e.confirmed = append(e.confirmed, id)
				if e.db != nil {
					for i := range e.db.files {
						if e.db.files[i].Path == r.path {
							e.db.files[i].Confirmed = true
						}
					}
				}
				return data("confirmUploadWebAppFiles", map[string]any{"id": id})
			}
		}
		return fail("no such file")
	}
	return fail("unexpected document: " + q)
}

// appsToolRig is the app tools over a publisher on the publish fakes and the
// fake engine, called as user u-1.
func appsToolRig(t *testing.T, admit bool) (*mcpTools, *appsEngine, *publishDB, *liveApps, string) {
	t.Helper()
	p, db, live, dir := publishRig(t, admit)
	eng := newAppsEngine()
	eng.db = db
	return &mcpTools{exec: eng.exec, publisher: p}, eng, db, live, dir
}

func appsCtx() context.Context {
	return auth.WithUser(mcpCtx("claude-code"), auth.User{ID: "u-1", Kind: "human"})
}

type uploadResult struct {
	VersionID string `json:"version_id"`
	GroupID   string `json:"group_id"`
	Files     []struct {
		Path    string `json:"path"`
		URL     string `json:"url"`
		Method  string `json:"method"`
		Headers []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"headers"`
		ExpiresAt string `json:"expires_at"`
	} `json:"files"`
}

func TestMCPAppUpload_CreatesVersionAndReturnsAddresses(t *testing.T) {
	tools, eng, _, _, _ := appsToolRig(t, true)

	out, err := call(t, tools, appsCtx(), "app_upload",
		`{"label":"first","files":[{"path":"index.html","size_bytes":12},{"path":"assets/app.js","size_bytes":34,"mime_type":"text/javascript"}]}`)
	if err != nil {
		t.Fatalf("app_upload: %v", err)
	}
	var res uploadResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, out)
	}
	if res.VersionID != "v-new" || res.GroupID != "g-root" {
		t.Errorf("version %q group %q, want v-new in the root group g-root", res.VersionID, res.GroupID)
	}
	if len(res.Files) != 2 || res.Files[0].Path != "index.html" || res.Files[1].Path != "assets/app.js" {
		t.Fatalf("files = %+v, want index.html then assets/app.js", res.Files)
	}
	f := res.Files[0]
	if f.URL != "https://bucket.test/apps/v-new/index.html?sig=abc" || f.Method != "PUT" || f.ExpiresAt != "2026-12-22T20:00:00Z" {
		t.Errorf("first file = %+v", f)
	}
	if len(f.Headers) != 1 || f.Headers[0].Name != "Content-Type" || f.Headers[0].Value != "text/html" {
		t.Errorf("first file headers = %+v, want Content-Type text/html chosen by extension", f.Headers)
	}
	if len(res.Files[1].Headers) != 1 || res.Files[1].Headers[0].Value != "text/javascript" {
		t.Errorf("second file headers = %+v, want the given mime type", res.Files[1].Headers)
	}

	if len(eng.versions) != 1 || eng.versions[0]["groupId"] != "g-root" || eng.versions[0]["createdBy"] != "u-1" || eng.versions[0]["label"] != "first" {
		t.Errorf("version input = %+v", eng.versions)
	}
	if len(eng.uploads) != 2 {
		t.Fatalf("uploads = %+v, want two", eng.uploads)
	}
	u := eng.uploads[1]
	if u["groupId"] != "g-root" || u["versionId"] != "v-new" || u["path"] != "assets/app.js" || u["filename"] != "app.js" || u["mimeType"] != "text/javascript" || u["sizeBytes"] != int64(34) {
		t.Errorf("second upload input = %+v", u)
	}
	for i, id := range eng.users {
		if id != "u-1" || eng.sources[i] != "mcp" || eng.messages[i] != "client: claude-code" {
			t.Errorf("engine call %d ran as %q source %q message %q, want the caller, mcp and the client note", i, id, eng.sources[i], eng.messages[i])
		}
	}

	// A handle names that group, and an empty one is the root group.
	out, err = call(t, tools, appsCtx(), "app_upload", `{"group":"acme","files":[{"path":"index.html","size_bytes":1}]}`)
	if err != nil {
		t.Fatalf("app_upload group: %v", err)
	}
	var res2 uploadResult
	if err := json.Unmarshal([]byte(out), &res2); err != nil || res2.GroupID != "g-acme" {
		t.Errorf("group result = %+v (%v), want g-acme", res2, err)
	}
	if eng.versions[1]["groupId"] != "g-acme" {
		t.Errorf("version group = %v, want g-acme", eng.versions[1]["groupId"])
	}
	if _, ok := eng.versions[1]["label"]; ok {
		t.Errorf("an omitted label must not be sent: %+v", eng.versions[1])
	}
	if _, err := call(t, tools, appsCtx(), "app_upload", `{"group":"","files":[{"path":"index.html","size_bytes":1}]}`); err != nil {
		t.Fatal(err)
	}
	if eng.versions[2]["groupId"] != "g-root" {
		t.Errorf("empty group = %v, want the root group", eng.versions[2]["groupId"])
	}
}

func TestMCPAppUpload_RefusesBeforeWriting(t *testing.T) {
	cases := []struct {
		name, args, want string
		off              func(p *appPublisher)
	}{
		{name: "publishing off", args: `{"files":[{"path":"index.html","size_bytes":1}]}`,
			want: "OMNI_APPS_DIR is not set; publishing is disabled", off: func(p *appPublisher) { p.appsDir = "" }},
		{name: "no storage", args: `{"files":[{"path":"index.html","size_bytes":1}]}`,
			want: "web app file storage is not configured", off: func(p *appPublisher) { p.store = nil }},
		{name: "files missing", args: `{}`, want: "files is required"},
		{name: "files empty", args: `{"files":[]}`, want: "files is required"},
		{name: "unsafe path", args: `{"files":[{"path":"index.html","size_bytes":1},{"path":"../x.js","size_bytes":1}]}`,
			want: `file path "../x.js" is not a safe relative path inside the version directory`},
		{name: "duplicate path", args: `{"files":[{"path":"index.html","size_bytes":1},{"path":"index.html","size_bytes":1}]}`,
			want: `file path "index.html" is claimed by more than one row of the version`},
		{name: "no index.html", args: `{"files":[{"path":"app.js","size_bytes":1}]}`, want: "version has no index.html"},
		{name: "negative size", args: `{"files":[{"path":"index.html","size_bytes":-1}]}`, want: "size_bytes must not be negative"},
		{name: "missing size", args: `{"files":[{"path":"index.html"}]}`, want: "size_bytes is required"},
		{name: "unknown group", args: `{"group":"nope","files":[{"path":"index.html","size_bytes":1}]}`, want: `unknown group "nope"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tools, eng, _, _, _ := appsToolRig(t, true)
			if c.off != nil {
				c.off(tools.publisher)
			}
			out, err := call(t, tools, appsCtx(), "app_upload", c.args)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v (out %q), want it to contain %q", err, out, c.want)
			}
			if len(eng.versions) != 0 || len(eng.uploads) != 0 {
				t.Errorf("a refused call wrote rows: versions %+v uploads %+v", eng.versions, eng.uploads)
			}
		})
	}
	t.Run("no publisher", func(t *testing.T) {
		eng := newAppsEngine()
		tools := &mcpTools{exec: eng.exec}
		for _, name := range []string{"app_upload", "app_publish"} {
			_, err := call(t, tools, appsCtx(), name, `{"version_id":"v-1","files":[{"path":"index.html","size_bytes":1}]}`)
			if err == nil || err.Error() != "web app publishing is not available" {
				t.Errorf("%s: err = %v", name, err)
			}
		}
	})
}

func TestMCPAppUpload_ResultOverLimitIsAnError(t *testing.T) {
	tools, _, _, _, _ := appsToolRig(t, true)
	args := `{"files":[{"path":"index.html","size_bytes":1},{"path":"assets/app.js","size_bytes":1}]}`

	// Under the limit the whole reply comes back; it is the reply's size
	// that decides, so find it first.
	full, err := call(t, tools, appsCtx(), "app_upload", args)
	if err != nil {
		t.Fatal(err)
	}
	tools.limit = len(full) - 1
	out, err := call(t, tools, appsCtx(), "app_upload", args)
	if err == nil {
		t.Fatalf("a reply over the limit came back as a result: %q", out)
	}
	for _, want := range []string{"2 files", strconv.Itoa(len(full)), strconv.Itoa(tools.limit)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to name %q", err, want)
		}
	}
	if out != "" || strings.Contains(out, "truncated") {
		t.Errorf("out = %q, want no result at all", out)
	}
	// Exactly at the limit is fine and untouched.
	tools.limit = len(full)
	if out, err = call(t, tools, appsCtx(), "app_upload", args); err != nil || strings.Contains(out, "truncated") {
		t.Errorf("at the limit: out %q err %v", out, err)
	}
}

// unconfirmedRig is a publish rig whose version v-1 has its two files
// uploaded but not confirmed, as app_upload leaves them after the PUTs.
func unconfirmedRig(t *testing.T, admit bool) (*mcpTools, *appsEngine, *publishDB, *liveApps, string) {
	tools, eng, db, live, dir := appsToolRig(t, admit)
	eng.rows["v-1"] = []*appsFileRow{{id: "f-1", path: "index.html"}, {id: "f-2", path: "assets/app.js"}}
	for i := range db.files {
		db.files[i].Confirmed = false
	}
	return tools, eng, db, live, dir
}

func TestMCPAppPublish_ConfirmsThenPublishes(t *testing.T) {
	tools, eng, db, live, appsDir := unconfirmedRig(t, true)

	out, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-1"}`)
	if err != nil {
		t.Fatalf("app_publish: %v", err)
	}
	var res struct {
		VersionID string `json:"version_id"`
		GroupID   string `json:"group_id"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, out)
	}
	if res.VersionID != "v-1" || res.GroupID != "g-root" || res.URL != "https://app.example.test/" {
		t.Errorf("result = %+v", res)
	}
	if strings.Join(eng.confirmed, ",") != "f-1,f-2" {
		t.Errorf("confirmed = %v, want both files", eng.confirmed)
	}
	for i, id := range eng.users {
		if id != "u-1" || eng.sources[i] != "mcp" {
			t.Errorf("engine call %d ran as %q source %q", i, id, eng.sources[i])
		}
	}
	if db.tx == nil || !db.tx.committed {
		t.Fatalf("publish did not commit")
	}
	joined := strings.Join(db.tx.stmts, "\n")
	if !strings.Contains(joined, "live_version_id") || !strings.Contains(joined, "UPDATE webappversions SET published_at") {
		t.Errorf("transaction lacks the live pointer or published_at: %s", joined)
	}
	if live.Dir() != appsDir+"/v-1" {
		t.Errorf("live dir = %q, want %q", live.Dir(), appsDir+"/v-1")
	}

	// A version whose files are all confirmed already publishes without
	// confirming anything again.
	eng.confirmed = nil
	if _, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-1"}`); err != nil {
		t.Fatalf("republish: %v", err)
	}
	if len(eng.confirmed) != 0 {
		t.Errorf("confirmed again: %v", eng.confirmed)
	}
}

func TestMCPAppPublish_MissingBytesNamesThePath(t *testing.T) {
	tools, eng, db, live, _ := unconfirmedRig(t, true)
	eng.missing["assets/app.js"] = true

	out, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-1"}`)
	if err == nil || !strings.Contains(err.Error(), "assets/app.js") {
		t.Fatalf("err = %v (out %q), want it to name assets/app.js", err, out)
	}
	if db.tx != nil {
		t.Error("nothing may be committed when a file's bytes are missing")
	}
	if live.Dir() != "" {
		t.Errorf("live dir = %q, want it unchanged", live.Dir())
	}
	if row := publishAuditRow(db); row != nil {
		t.Errorf("a failed publish wrote an app.publish row: %v", row)
	}
}

func TestMCPAppPublish_RefusalsCarryRouteMessages(t *testing.T) {
	t.Run("unknown version", func(t *testing.T) {
		tools, eng, db, _, _ := unconfirmedRig(t, true)
		db.versionGroup = ""
		_, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-9"}`)
		if err == nil || err.Error() != "unknown version" {
			t.Fatalf("err = %v", err)
		}
		if len(eng.confirmed) != 0 {
			t.Errorf("confirmed %v before the version was known", eng.confirmed)
		}
	})
	t.Run("no write grant", func(t *testing.T) {
		tools, _, db, live, _ := appsToolRig(t, false)
		_, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-1"}`)
		if err == nil || err.Error() != "no write grant reaching the version's group" {
			t.Fatalf("err = %v", err)
		}
		if db.tx != nil || live.Dir() != "" {
			t.Error("a refused publish went live")
		}
	})
	t.Run("publishing off", func(t *testing.T) {
		tools, _, _, _, _ := appsToolRig(t, true)
		tools.publisher.appsDir = ""
		_, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-1"}`)
		if err == nil || err.Error() != "OMNI_APPS_DIR is not set; publishing is disabled" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing version_id", func(t *testing.T) {
		tools, _, _, _, _ := appsToolRig(t, true)
		_, err := call(t, tools, appsCtx(), "app_publish", `{}`)
		if err == nil || err.Error() != "version_id is required" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("only the main app", func(t *testing.T) {
		tools, _, db, _, _ := appsToolRig(t, true)
		db.versionGroup = "g-acme"
		_, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-1"}`)
		if err == nil || err.Error() != "only the main app can be published" {
			t.Fatalf("err = %v", err)
		}
	})
}

// publishAuditRow is the app.publish insert's arguments, nil when none.
func publishAuditRow(db *publishDB) []any {
	for i, sql := range db.stmts {
		if strings.Contains(sql, "INTO auditevents") && len(db.args[i]) > 9 && db.args[i][3] == "app.publish" {
			return db.args[i]
		}
	}
	return nil
}

func TestMCPAppPublish_TrailSourceIsMCP(t *testing.T) {
	tools, _, db, _, _ := appsToolRig(t, true)
	if _, err := call(t, tools, appsCtx(), "app_publish", `{"version_id":"v-1"}`); err != nil {
		t.Fatal(err)
	}
	row := publishAuditRow(db)
	if row == nil {
		t.Fatal("no app.publish trail row")
	}
	if row[8] != "mcp" || row[7] != "version v-1 published; client: claude-code" || row[0] != "u-1" {
		t.Errorf("trail row = actor %v message %v source %v", row[0], row[7], row[8])
	}
	if row[9] != "203.0.113.9:1234" {
		t.Errorf("request address = %v", row[9])
	}

	// The route records source admin, as before.
	p, rdb, _, _ := publishRig(t, true)
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("route status = %d: %s", w.Code, w.Body.String())
	}
	row = publishAuditRow(rdb)
	if row == nil || row[8] != "admin" || row[7] != "version v-1 published" {
		t.Errorf("route trail row = %v", row)
	}
}
