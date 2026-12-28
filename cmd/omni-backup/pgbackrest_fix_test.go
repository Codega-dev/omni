package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/internal/b2"
)

// TestSweep_PagedFakeB2: a fake B2 that answers b2_list_file_versions in
// pages of three, honouring the prefix, holds hidden versions under
// pgbackrest/ and under db/, audit/ and paths/. Only the hidden versions
// under <prefix>/pgbackrest/ are deleted; the visible one never is.
func TestSweep_PagedFakeB2(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups/dom" })
	type ver struct{ id, name, action string }
	all := []ver{
		{"1", "backups/dom/audit/m.csv", "upload"},
		{"2", "backups/dom/audit/m.csv", "upload"},
		{"3", "backups/dom/db/5min/x.dump", "upload"},
		{"4", "backups/dom/db/5min/x.dump", "upload"},
		{"5", "backups/dom/paths/etc/x", "upload"},
		{"6", "backups/dom/paths/etc/x", "upload"},
		{"7", "backups/dom/pgbackrest/a", "upload"}, // newest first within a name
		{"8", "backups/dom/pgbackrest/a", "upload"},
		{"9", "backups/dom/pgbackrest/b", "hide"},
		{"10", "backups/dom/pgbackrest/b", "upload"},
		{"11", "backups/dom/pgbackrest/c", "upload"},
		{"12", "backups/dom/pgbackrest/c", "upload"},
	}
	// Within one name B2 lists the newest first; give older ids lower time.
	stamp := map[string]int64{}
	for i, v := range all {
		stamp[v.id] = int64(1000 - i) // listing order = newest first
	}
	var mu sync.Mutex
	var deleted []string
	pages := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/b2_authorize_account"):
			answer(map[string]any{"apiUrl": srv.URL, "downloadUrl": srv.URL, "accountId": "acct", "authorizationToken": "tok"})
		case strings.HasSuffix(r.URL.Path, "/b2_list_buckets"):
			answer(map[string]any{"buckets": []map[string]string{{"bucketId": "bk"}}})
		case strings.HasSuffix(r.URL.Path, "/b2_list_file_versions"):
			pages++
			prefix, _ := body["prefix"].(string)
			startID, _ := body["startFileId"].(string)
			var scoped []ver
			for _, v := range all {
				if strings.HasPrefix(v.name, prefix) {
					scoped = append(scoped, v)
				}
			}
			from := 0
			if startID != "" {
				for i, v := range scoped {
					if v.id == startID {
						from = i
					}
				}
			}
			end := from + 3
			out := map[string]any{}
			if end < len(scoped) {
				out["nextFileName"], out["nextFileId"] = scoped[end].name, scoped[end].id
			} else {
				end = len(scoped)
			}
			files := []map[string]any{}
			for _, v := range scoped[from:end] {
				files = append(files, map[string]any{"fileId": v.id, "fileName": v.name, "action": v.action, "uploadTimestamp": stamp[v.id]})
			}
			out["files"] = files
			answer(out)
		case strings.HasSuffix(r.URL.Path, "/b2_delete_file_version"):
			deleted = append(deleted, body["fileId"].(string)+"|"+body["fileName"].(string))
			answer(map[string]any{})
		default:
			t.Errorf("unexpected B2 call %s", r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	c := b2.NewWithAuthURL("kid", "key", "bkt", srv.URL+"/b2api/v2/b2_authorize_account")
	if err := c.Authorize(); err != nil {
		t.Fatal(err)
	}
	if err := sweepHiddenVersions(c, cfg.B2Prefix+"/pgbackrest/"); err != nil {
		t.Fatal(err)
	}
	if pages < 2 {
		t.Fatalf("listing used %d page(s), want more than one", pages)
	}
	sort.Strings(deleted)
	// a: 7 visible (newest), 8 hidden. b: hide marker is newest, so 10 is
	// hidden. c: 11 visible, 12 hidden.
	want := []string{"10|backups/dom/pgbackrest/b", "12|backups/dom/pgbackrest/c", "8|backups/dom/pgbackrest/a"}
	if strings.Join(deleted, ",") != strings.Join(want, ",") {
		t.Fatalf("deleted = %v, want %v", deleted, want)
	}
	for _, d := range deleted {
		if !strings.Contains(d, "/pgbackrest/") {
			t.Errorf("deleted outside pgbackrest: %s", d)
		}
	}
}

// TestPgBackRestSchedule_AbsentRunsAsBefore: with no pgbackrest binary a
// schedule pass runs nothing, changes no state, and says so once.
func TestPgBackRestSchedule_AbsentRunsAsBefore(t *testing.T) {
	withCfg(t, func(c *Config) { c.PgUnit = "postgresql-18.service" })
	logLines := setLogCapture(t)
	r := &fakeRunner{respond: func(string, []string) ([]byte, error) { return nil, nil }}
	withRunner(t, r)
	oldExists := pgBackRestExists
	pgBackRestExists = func() bool { return false }
	t.Cleanup(func() { pgBackRestExists = oldExists })
	pgBackRestDisabledLogged = sync.Once{}
	st := &localState{LastBackupAt: map[string]string{}}
	for i := 0; i < 3; i++ {
		pgBackRestSchedule(st, time.Now(), &backupBackoff{})
		pgBackRestScheduleAsync(st, time.Now(), &backupBackoff{})
	}
	for pgBackRestRunning.Load() {
		time.Sleep(time.Millisecond)
	}
	if err := pgBackRestSetup(fakeS3Client{url: "https://s3.example.com"}); err != nil {
		t.Fatal(err)
	}
	if len(st.LastBackupAt) != 0 || len(r.all()) != 0 {
		t.Errorf("state %v, commands %v: want none", st.LastBackupAt, r.all())
	}
	n := 0
	for _, l := range *logLines {
		if strings.Contains(l, "pgbackrest: not available") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("logged %d times, want once: %v", n, *logLines)
	}
}

// TestPgBackRestSetup_OrderAndReload: archive settings come before the
// stanza; with archive_mode already on only a reload is needed, no restart;
// every pgbackrest call and the archive command carry --config; the WAL
// switch SQL is valid.
func TestPgBackRestSetup_OrderAndReload(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) {
		c.B2Prefix, c.PgDataDir, c.PgBackRestConfig = "backups", dir+"/data", filepath.Join(dir, "pgbackrest.conf")
		c.PGHost, c.PGUser, c.PGDatabase, c.PgUnit = "/run/postgresql", "postgres", "omni", "postgresql-18.service"
	})
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		if contains(args, "current_setting") {
			return []byte("on|other command|0"), nil
		}
		if name == "pgbackrest" && contains(args, "info") {
			return nil, errTest
		}
		return nil, nil
	}}
	withRunner(t, r)
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	t.Cleanup(func() { pgBackRestExists, pgUnitExists = oldAvail, oldExists })
	pgBackRestSetupOK.Store(false)
	t.Cleanup(func() { pgBackRestSetupOK.Store(false) })
	if err := pgBackRestSetup(fakeS3Client{url: "https://s3.example.com"}); err != nil {
		t.Fatal(err)
	}
	if !pgBackRestSetupOK.Load() {
		t.Error("setup not marked done")
	}
	alter, stanza, reload := -1, -1, false
	for i, c := range r.all() {
		switch {
		case strings.HasPrefix(c, "systemctl restart"):
			t.Errorf("restart for a reloadable change: %s", c)
		case strings.Contains(c, "ALTER SYSTEM SET archive_command"):
			alter = i
		case strings.Contains(c, "pg_reload_conf"):
			reload = true
		case strings.Contains(c, "stanza-create"):
			stanza = i
		}
		if strings.HasPrefix(c, "pgbackrest ") && !strings.Contains(c, "--config="+cfg.PgBackRestConfig) {
			t.Errorf("pgbackrest without --config: %s", c)
		}
	}
	if alter < 0 || stanza < 0 || alter > stanza || !reload {
		t.Errorf("order: alter=%d stanza=%d reload=%v; want settings, reload, then stanza", alter, stanza, reload)
	}
	if !strings.Contains(pgBackRestArchiveCommand(), "--config="+cfg.PgBackRestConfig) {
		t.Errorf("archive command lacks --config: %s", pgBackRestArchiveCommand())
	}
}

func TestWalSwitchSQL(t *testing.T) {
	withCfg(t, func(c *Config) { c.PGHost = "/run/postgresql" })
	r := &fakeRunner{respond: func(string, []string) ([]byte, error) { return []byte("00000001000000000000000A\n"), nil }}
	withRunner(t, r)
	seg, err := walSwitchFunc()
	if err != nil || seg != "00000001000000000000000A" {
		t.Fatalf("seg %q err %v", seg, err)
	}
	joined := strings.Join(r.all(), "\n")
	if !strings.Contains(joined, "pg_walfile_name(pg_switch_wal() - 1::numeric)") || strings.Contains(joined, "byte") {
		t.Errorf("unexpected SQL: %s", joined)
	}
}

func TestParsePgBackRestInfo_RealShape(t *testing.T) {
	doc := `[{"name":"omni","backup":[
	 {"type":"full","timestamp":{"start":1700000000,"stop":1700000100}},
	 {"type":"incr","timestamp":{"start":1700090000,"stop":1700090100}}],"status":{"code":0}}]`
	full, anyT, err := parsePgBackRestInfo([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if full.Unix() != 1700000100 || anyT.Unix() != 1700090100 {
		t.Errorf("full %v any %v", full, anyT)
	}
	if f, a, err := parsePgBackRestInfo([]byte(`[]`)); err != nil || !f.IsZero() || !a.IsZero() {
		t.Errorf("empty: %v %v %v", f, a, err)
	}
}

// TestPgBackRestSchedule_RetriesSetup: a setup that failed is retried by
// the background pass with the back-off, and the pass goes on once it works.
func TestPgBackRestSchedule_RetriesSetup(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) {
		c.B2Prefix, c.PgDataDir, c.PgBackRestConfig = "backups", dir+"/data", filepath.Join(dir, "pgbackrest.conf")
	})
	calls := 0
	oldNew, oldClient := newS3Client, pgBackRestClient
	newS3Client = func() pgBackRestB2 {
		calls++
		if calls == 1 {
			return fakeS3Client{err: errTest}
		}
		return fakeS3Client{url: "https://s3.example.com"}
	}
	pgBackRestClient = &b2.Client{}
	t.Cleanup(func() { newS3Client, pgBackRestClient = oldNew, oldClient; pgBackRestSetupOK.Store(false) })
	pgBackRestSetupOK.Store(false)
	withRunner(t, &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		switch {
		case contains(args, "current_setting"):
			return []byte("on|" + pgBackRestArchiveCommand() + "|300"), nil
		case contains(args, "--output=json"):
			return []byte(`[{"name":"omni","backup":[{"type":"full","timestamp":{"start":4102444800,"stop":4102444800}}]}]`), nil
		}
		return nil, nil
	}})
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	oldSwitch, oldArch := walSwitchFunc, walArchivedFunc
	walSwitchFunc = func() (string, error) { return "A", nil }
	walArchivedFunc = func() (string, error) { return "A", nil }
	t.Cleanup(func() {
		pgBackRestExists, pgUnitExists = oldAvail, oldExists
		walSwitchFunc, walArchivedFunc = oldSwitch, oldArch
	})
	st := &localState{LastBackupAt: map[string]string{}, LastPgBackRestExpire: time.Now().Format(time.RFC3339)}
	bo := &backupBackoff{}
	now := time.Now()
	pgBackRestSchedule(st, now, bo)
	if pgBackRestSetupOK.Load() || st.LastBackupAt["wal"] != "" {
		t.Fatal("first pass should fail setup and stop")
	}
	// Inside the back-off nothing is retried.
	pgBackRestSchedule(st, now.Add(time.Second), bo)
	if calls != 1 {
		t.Errorf("retried inside the back-off: %d calls", calls)
	}
	pgBackRestSchedule(st, now.Add(time.Hour), bo)
	if !pgBackRestSetupOK.Load() || st.LastBackupAt["wal"] == "" {
		t.Errorf("retry did not complete setup and continue: ok=%v state=%v", pgBackRestSetupOK.Load(), st.LastBackupAt)
	}
}
