package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// recordingAuditDB captures the SQL the trail recorder issues, in order —
// the recorder-DB style of plugins_store_test.go. Inserts resolve
// with incrementing row ids; Exec (the pg_notify publish) records too.
type recordingAuditDB struct {
	stmts []string
	args  [][]any
	n     int
}

type auditFakeRow struct {
	id string
}

func (r auditFakeRow) Scan(dest ...any) error {
	*(dest[0].(*string)) = r.id
	return nil
}

func (r *recordingAuditDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	r.stmts = append(r.stmts, sql)
	r.args = append(r.args, args)
	return pgconn.CommandTag{}, nil
}

func (r *recordingAuditDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	r.stmts = append(r.stmts, sql)
	r.args = append(r.args, args)
	r.n++
	return auditFakeRow{id: fmt.Sprintf("audit-%d", r.n)}
}

// auditKinds compresses the SQL log into a readable trace: one entry per
// trail row (action + result) and one per published event.
func (r *recordingAuditDB) auditKinds() []string {
	var out []string
	for i, s := range r.stmts {
		switch {
		case strings.Contains(s, "INSERT INTO auditevents"):
			action, _ := r.args[i][3].(string)
			result, _ := r.args[i][9].(string)
			out = append(out, "audit:"+action+":"+result)
		case strings.Contains(s, "pg_notify"):
			out = append(out, "event")
		default:
			out = append(out, "other")
		}
	}
	return out
}

func auditTestSchema(t *testing.T) ir.Schema {
	t.Helper()
	return parseSchema(t, `
table Widgets {
  id   uuid pk
  name text
}
table Secrets {
  id       uuid pk
  password text ? hidden
}
table Plain {
  id   uuid pk
  name text
}
table Watched {
  id   uuid pk
  name text
  @audited
}
`)
}

func newTestRecorder(db *recordingAuditDB) *auditRecorder {
	var dropped int
	return &auditRecorder{db: db, log: testLogger(), drop: func() { dropped++ }, pending: map[string][]map[string]any{}}
}

// TestAuditCapture_EveryMutationKindEmitsOneRow: create, update, and
// delete each emit exactly one trail row plus its event. Updates carry
// before+after, deletes carry before, creates carry after.
func TestAuditCapture_EveryMutationKindEmitsOneRow(t *testing.T) {
	s := auditTestSchema(t)
	src := &stubSource{rows: map[string][]map[string]any{
		"Widgets": {{"id": "w1", "name": "old"}},
	}}
	db := &recordingAuditDB{}
	rec := newTestRecorder(db)
	h := NewHooks()
	RegisterAuditHooks(s, src, h, rec)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})

	wid := s.Tables["Widgets"]
	if err := h.RunAfterCreate(ctx, wid, map[string]any{"id": "w2", "name": "new"}); err != nil {
		t.Fatalf("after_create: %v", err)
	}
	if err := h.RunBeforeUpdate(ctx, wid, "w1", map[string]any{"name": "new"}); err != nil {
		t.Fatalf("before_update: %v", err)
	}
	if err := h.RunAfterUpdate(ctx, wid, map[string]any{"id": "w1", "name": "new"}); err != nil {
		t.Fatalf("after_update: %v", err)
	}
	if err := h.RunBeforeDelete(ctx, wid, "w1"); err != nil {
		t.Fatalf("before_delete: %v", err)
	}
	if err := h.RunAfterDelete(ctx, wid, "w1"); err != nil {
		t.Fatalf("after_delete: %v", err)
	}

	want := []string{
		"audit:create:ok", "event",
		"audit:update:ok", "event",
		"audit:delete:ok", "event",
	}
	if got := db.auditKinds(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("trail = %v, want %v", got, want)
	}
	// Update row carries both snapshots; the before-image is the stub's
	// pre-mutation row.
	updateArgs := db.args[2]
	if updateArgs[7] == nil {
		t.Error("update row has no before snapshot")
	} else if before, _ := updateArgs[7].(string); !strings.Contains(before, "old") {
		t.Errorf("update before = %s, want the pre-mutation row", before)
	}
	if after, _ := updateArgs[8].(string); !strings.Contains(after, "new") {
		t.Errorf("update after = %s, want the post-mutation row", after)
	}
	// Delete row carries before only.
	deleteArgs := db.args[4]
	if deleteArgs[7] == nil {
		t.Error("delete row has no before snapshot")
	}
	if deleteArgs[8] != nil {
		t.Errorf("delete row has after = %v, want nil", deleteArgs[8])
	}
	// Create row carries after only.
	createArgs := db.args[0]
	if createArgs[7] != nil {
		t.Errorf("create row has before = %v, want nil", createArgs[7])
	}
}

// TestAuditCapture_MCPSourceAndNoteReachTheRow pins what record hands the
// database: a mutation under the MCP source with a client note writes
// source "mcp" and the note into the insert's source and message
// arguments, in the order the INSERT's columns name them.
func TestAuditCapture_MCPSourceAndNoteReachTheRow(t *testing.T) {
	s := auditTestSchema(t)
	db := &recordingAuditDB{}
	rec := newTestRecorder(db)
	h := NewHooks()
	RegisterAuditHooks(s, &stubSource{rows: map[string][]map[string]any{}}, h, rec)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	ctx = WithAuditRequest(ctx, "203.0.113.9:1234", "mcp")
	ctx = WithAuditMessage(ctx, "client: claude-code")

	if err := h.RunAfterCreate(ctx, s.Tables["Widgets"], map[string]any{"id": "w9", "name": "n"}); err != nil {
		t.Fatalf("after_create: %v", err)
	}
	if len(db.args) == 0 || !strings.Contains(db.stmts[0], "INSERT INTO auditevents") {
		t.Fatalf("no audit insert recorded: %v", db.stmts)
	}
	// The column list is the contract: find message/source/request_ip
	// positions in the SQL instead of trusting argument indexes.
	cols := auditInsertSQL[strings.Index(auditInsertSQL, "(")+1:]
	cols = cols[:strings.Index(cols, ")")]
	idx := map[string]int{}
	for i, c := range strings.Split(cols, ",") {
		idx[strings.TrimSpace(c)] = i
	}
	args := db.args[0]
	if got := args[idx["source"]]; got != "mcp" {
		t.Errorf("source arg = %v, want mcp", got)
	}
	if got := args[idx["message"]]; got != "client: claude-code" {
		t.Errorf("message arg = %v, want the client note", got)
	}
	if got := args[idx["request_ip"]]; got != "203.0.113.9:1234" {
		t.Errorf("request_ip arg = %v", got)
	}
}

// TestAuditCapture_DelegatedActorReachesViaID: a write under a delegated
// token records the person as actor_id and the acting plugin as via_id; a
// write without one leaves via_id null.
func TestAuditCapture_DelegatedActorReachesViaID(t *testing.T) {
	s := auditTestSchema(t)
	cols := auditInsertSQL[strings.Index(auditInsertSQL, "(")+1:]
	cols = cols[:strings.Index(cols, ")")]
	idx := map[string]int{}
	for i, c := range strings.Split(cols, ",") {
		idx[strings.TrimSpace(c)] = i
	}
	if idx["via_id"] != len(idx)-1 || !strings.Contains(auditInsertSQL, "'engine', $14)") {
		t.Fatalf("auditInsertSQL must name via_id last, as $14: %s", auditInsertSQL)
	}
	for name, tc := range map[string]struct {
		user auth.User
		want any
	}{
		"delegated": {auth.User{ID: "u1", Kind: "human", Audience: auth.DelegatedAudience, Actor: "plugin-chat"}, "plugin-chat"},
		"direct":    {auth.User{ID: "u1", Kind: "human"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			db := &recordingAuditDB{}
			h := NewHooks()
			RegisterAuditHooks(s, &stubSource{rows: map[string][]map[string]any{}}, h, newTestRecorder(db))
			ctx := auth.WithUser(context.Background(), tc.user)
			if err := h.RunAfterCreate(ctx, s.Tables["Widgets"], map[string]any{"id": "w9", "name": "n"}); err != nil {
				t.Fatalf("after_create: %v", err)
			}
			if len(db.args) == 0 || !strings.Contains(db.stmts[0], "INSERT INTO auditevents") {
				t.Fatalf("no audit insert recorded: %v", db.stmts)
			}
			args := db.args[0]
			if got := args[idx["actor_id"]]; got != "u1" {
				t.Errorf("actor_id arg = %v, want u1", got)
			}
			// origin is a literal, not a parameter, so via_id — the
			// last column — is the last argument.
			if got := args[len(args)-1]; got != tc.want {
				t.Errorf("via_id arg = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAuditRedaction_TableDriven: every entry of the redaction list
// redacts, plus the config_secrets_set marker rule. One subtest per
// entry — add a column to the list and this test names the missing
// coverage.
func TestAuditRedaction_TableDriven(t *testing.T) {
	cases := []struct {
		table string
		col   string
		row   map[string]any
	}{
		{"Users", "password", map[string]any{"id": "u1", "email": "a@b.c", "password": "$2a$10$hash"}},
		{"ApiKeys", "key_hash", map[string]any{"id": "k1", "key_hash": "sha256:abc", "name": "dev"}},
		{"Plugins", "config", map[string]any{"id": "r1", "name": "ears", "config": map[string]any{"K": "v"}}},
		{"Plugins", "config_secrets_set", map[string]any{"id": "r1", "config_secrets_set": map[string]any{"K": true}}},
	}
	for _, c := range cases {
		t.Run(c.table+"."+c.col, func(t *testing.T) {
			got := redactSnapshot(c.table, c.row)
			v, ok := got[c.col]
			if !ok {
				t.Fatalf("redacted snapshot dropped column %q", c.col)
			}
			m, ok := v.(map[string]any)
			if !ok || m["redacted"] != true {
				t.Errorf("%s.%s = %v, want {\"redacted\": true}", c.table, c.col, v)
			}
			// Non-secret siblings survive.
			if c.table == "Users" && got["email"] != "a@b.c" {
				t.Errorf("non-secret column clobbered: %v", got)
			}
		})
	}
}

// TestAuditRedaction_ConfigSecretsSetMarker: secret keys named by the
// marker redact per-key while non-secret config stays readable.
func TestAuditRedaction_ConfigSecretsSetMarker(t *testing.T) {
	row := map[string]any{
		"id":   "r1",
		"name": "ears",
		"config": map[string]any{
			"EARS_MODEL_DIR": "/models",
			"EARS_TOKEN":     "s3cr3t",
		},
		"config_secrets_set": map[string]any{"EARS_TOKEN": true},
	}
	got := redactSnapshot("Plugins", row)
	cfg, ok := got["config"].(map[string]any)
	if !ok {
		t.Fatalf("config = %v, want object", got["config"])
	}
	if cfg["EARS_MODEL_DIR"] != "/models" {
		t.Errorf("non-secret config clobbered: %v", cfg)
	}
	if m, ok := cfg["EARS_TOKEN"].(map[string]any); !ok || m["redacted"] != true {
		t.Errorf("secret config value = %v, want {\"redacted\": true}", cfg["EARS_TOKEN"])
	}
}

// TestAuditDenials_CarryReasons: a permission denial returns the error
// AND records a result=denied row carrying the reason.
func TestAuditDenials_CarryReasons(t *testing.T) {
	eng := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return nil, nil // default deny: no rules
	})
	db := &recordingAuditDB{}
	rec := newTestRecorder(db)
	h := NewHooks()
	RegisterPermissionHooks(h, eng, rec, nil, nil, ir.Schema{})

	target := ir.TableDef{Name: "Widgets"}
	err := h.RunBeforeCreate(context.Background(), target, map[string]any{"name": "x"})
	if err == nil {
		t.Fatal("expected denial, got nil")
	}
	got := db.auditKinds()
	if len(got) != 2 || got[0] != "audit:deny:denied" || got[1] != "event" {
		t.Fatalf("trail after denial = %v, want [audit:deny:denied event]", got)
	}
	if msg, _ := db.args[0][10].(string); !strings.Contains(msg, "not authorized") {
		t.Errorf("denial message = %q, want the reason", msg)
	}
}

// TestAuditReads_OnlyAuditedTables: reads record on @audited tables and
// nowhere else — full read-accounting would be a write-amplification
// footgun, so the default is off.
func TestAuditReads_OnlyAuditedTables(t *testing.T) {
	s := auditTestSchema(t)
	db := &recordingAuditDB{}
	rec := newTestRecorder(db)
	h := NewHooks()
	RegisterAuditHooks(s, &stubSource{rows: map[string][]map[string]any{}}, h, rec)
	ctx := context.Background()

	if err := h.RunAfterRead(ctx, s.Tables["Plain"], map[string]any{"id": "p1"}); err != nil {
		t.Fatalf("after_read plain: %v", err)
	}
	if len(db.stmts) != 0 {
		t.Fatalf("non-@audited read wrote %d statements — read-path cost must be zero there", len(db.stmts))
	}
	if err := h.RunAfterRead(ctx, s.Tables["Watched"], map[string]any{"id": "w1"}); err != nil {
		t.Fatalf("after_read watched: %v", err)
	}
	if got := db.auditKinds(); fmt.Sprint(got) != fmt.Sprint([]string{"audit:read:ok", "event"}) {
		t.Fatalf("trail after @audited read = %v", got)
	}
}

// TestAuditHookFan_NoOtherHooks: a mutation on a table with no other
// hooks still records — capture is central (one registration place),
// not per-table wiring.
func TestAuditHookFan_NoOtherHooks(t *testing.T) {
	s := parseSchema(t, `
table Lonely {
  id   uuid pk
  name text
}
`)
	src := &stubSource{rows: map[string][]map[string]any{"Lonely": {}}}
	db := &recordingAuditDB{}
	h := NewHooks()
	// Only the central capture — no permission hooks, no builtins, no
	// caller hooks.
	RegisterAuditHooks(s, src, h, newTestRecorder(db))
	gql, err := BuildGraphQLSchema(s, src, nil, h)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gql,
		RequestString: `mutation { createLonely(input: {name: "x"}) { id name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("mutation errors: %v", res.Errors)
	}
	if got := db.auditKinds(); fmt.Sprint(got) != fmt.Sprint([]string{"audit:create:ok", "event"}) {
		t.Fatalf("trail = %v, want one create row + event", got)
	}
}

// TestAuditSkipsTrailTable: writes to AuditEvents itself never
// self-record (no recursion, and status reads never mutate).
func TestAuditSkipsTrailTable(t *testing.T) {
	s := parseSchema(t, `
table AuditEvents {
  id          uuid pk
  occurred_at timestamptz
  action      text
  resource_type text
  result      text
  origin      text
}
table Widgets {
  id   uuid pk
  name text
}
`)
	db := &recordingAuditDB{}
	h := NewHooks()
	RegisterAuditHooks(s, &stubSource{rows: map[string][]map[string]any{}}, h, newTestRecorder(db))
	ctx := context.Background()
	_ = h.RunAfterCreate(ctx, s.Tables["AuditEvents"], map[string]any{"id": "a1"})
	_ = h.RunAfterRead(ctx, s.Tables["AuditEvents"], map[string]any{"id": "a1"})
	if len(db.stmts) != 0 {
		t.Fatalf("trail self-write produced %d statements — must be zero", len(db.stmts))
	}
}

// TestAuditUUIDSerialization: pgx [16]byte ids serialize to canonical
// 36-char UUID strings (the schema.go:1192 trap applies here too).
func TestAuditUUIDSerialization(t *testing.T) {
	raw := uuid.New()
	var arr [16]byte
	copy(arr[:], raw[:])
	row := map[string]any{"id": arr, "name": "x"}
	id, _ := auditIDs(row)
	if id != raw.String() {
		t.Errorf("resource id = %q, want canonical %q", id, raw.String())
	}
	if len(id) != 36 {
		t.Errorf("resource id length = %d, want 36", len(id))
	}
	if idStr := auditIDString(arr); idStr != raw.String() {
		t.Errorf("pending key id = %q, want %q", idStr, raw.String())
	}
}

// TestAuditFailOpen: a dead database never rejects completed work —
// the hook returns nil and the drop metric fires.
func TestAuditFailOpen(t *testing.T) {
	s := auditTestSchema(t)
	db := &failingAuditDB{}
	dropped := 0
	rec := &auditRecorder{db: db, log: testLogger(), drop: func() { dropped++ }, pending: map[string][]map[string]any{}}
	h := NewHooks()
	RegisterAuditHooks(s, &stubSource{rows: map[string][]map[string]any{}}, h, rec)
	if err := h.RunAfterCreate(context.Background(), s.Tables["Widgets"], map[string]any{"id": "w1"}); err != nil {
		t.Fatalf("after_create on dead DB returned %v — capture must be log-and-continue", err)
	}
	if dropped != 1 {
		t.Errorf("dropped = %d, want 1 — the tradeoff must stay visible as a metric", dropped)
	}
}

// failingAuditDB errors every write.
type failingAuditDB struct{}

func (failingAuditDB) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, fmt.Errorf("db down")
}

func (failingAuditDB) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	return auditErrRow{}
}

type auditErrRow struct{}

func (auditErrRow) Scan(...any) error { return fmt.Errorf("db down") }

// TestAuditSnapshot_UUIDsStayQueryable: pgx hands uuid columns over as
// [16]byte, which encoding/json would persist as number arrays —
// unjoinable to workflow state, which once blinded the funnel's dwell
// and links to every audited move. Snapshots normalize the uuid shapes
// to canonical strings; genuine []byte (bytea) passes through untouched.
func TestAuditSnapshot_UUIDsStayQueryable(t *testing.T) {
	db := &recordingAuditDB{}
	rec := newTestRecorder(db)
	raw := [16]byte{146, 204, 232, 64, 16, 167, 67, 162, 147, 168, 155, 13, 244, 14, 150, 231}
	want := uuid.UUID(raw).String()
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	before := map[string]any{"id": "w1", "state_id": raw, "payload": []byte{1, 2, 3}}
	after := map[string]any{"id": "w1", "state_id": uuid.UUID(raw), "name": "new"}
	rec.record(ctx, "update", "widgets", "w1", "g1", before, after, "")
	if len(db.args) == 0 {
		t.Fatal("no trail row recorded")
	}
	beforeJSON, _ := db.args[0][7].(string)
	afterJSON, _ := db.args[0][8].(string)
	if !strings.Contains(beforeJSON, `"`+want+`"`) {
		t.Errorf("before = %s; want canonical state_id %s", beforeJSON, want)
	}
	if strings.Contains(beforeJSON, "[146") {
		t.Errorf("before = %s; raw [16]byte leaked as a number array", beforeJSON)
	}
	if !strings.Contains(afterJSON, `"`+want+`"`) {
		t.Errorf("after = %s; want canonical state_id %s", afterJSON, want)
	}
	// Genuine bytea is not a uuid shape: it keeps its base64 form.
	if !strings.Contains(beforeJSON, `"payload":"AQID"`) {
		t.Errorf("before = %s; non-uuid []byte must pass through", beforeJSON)
	}
}

// BenchmarkAuditRecord_PerMutationCost measures the trail's per-mutation
// insert cost against a no-op DB (hook + marshal overhead, not Postgres
// latency) — don't assume it, measure it.
func BenchmarkAuditRecord_PerMutationCost(b *testing.B) {
	db := &recordingAuditDB{}
	rec := newTestRecorder(db)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	row := map[string]any{"id": "w1", "name": "x"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec.record(ctx, "create", "widgets", "w1", "", nil, row, "")
	}
}
