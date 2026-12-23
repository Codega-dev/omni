package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// recordingDB captures the SQL the store issues, in order. QueryRow
// statements resolve with a fixed row id; the first upsert per name
// reports inserted=true, later ones false — mimicking (xmax = 0).
type recordingDB struct {
	stmts    []string
	args     [][]any
	upserted map[string]bool
	// fragments is the applied schema fragment per plugin name, which the
	// store consults to decide whether a proposal still needs approval.
	fragments map[string]string
	// granted is the permission set the plugin role holds, keyed
	// "resource\x00action", consulted by permissionsSatisfied.
	granted map[string]bool
	// permRow stubs the plugins row grantDeclared reads, keyed by id.
	permRows map[string]permRow
	// pluginByName stubs the plugins row FragmentApplied reads, keyed by
	// plugin name. It reuses permRow, which already carries name,
	// identity, declared, status and proposed.
	pluginByName map[string]permRow
	// openRequest stubs the plugin's open AccessRequests ticket filed in
	// the system group: when hasOpen, the lookup returns openRequestID
	// with openRequestGrants; otherwise it reports no rows.
	hasOpen           bool
	openRequestID     string
	openRequestGrants string
	// pluginRows stubs the plugins row instantiateRoles reads, keyed by
	// plugin ref (name or id).
	pluginRows map[string]modulePluginRow
	// groups present for module enable, keyed by id.
	groups map[string]bool
	// requests stubs loaded AccessRequests tickets, keyed by ticket id.
	requests map[string]accessRequestRow
	// roleGroups stubs grouproles rows, keyed by role id.
	roleGroups map[string]roleGroupRow
	// memberCounts stubs role membership counts, keyed by role id.
	memberCounts map[string]int
	// pluginByIdentity stubs the plugins row approvePluginRequest reads,
	// keyed by principal (identity).
	pluginByIdentity map[string]pluginIdentityRow
	// attachments stubs the plugins row AttachmentForName reads, keyed by
	// name. Absent names read as no row ({pending, true}).
	attachments map[string]attachmentRow
	// identityAttachments stubs the row AttachmentForIdentity reads,
	// keyed by identity. Absent identities read as no row.
	identityAttachments map[string]attachmentRow
	// attachmentsMissingColumn, when true, makes attachment lookups fail
	// with undefined_column (42703), exercising the fail-open to
	// {approved, true}.
	attachmentsMissingColumn bool
	// enroll, when non-nil, stubs the enrolment-token columns per plugin
	// name: the stored token hash ("" = none). IssueEnrollToken's upsert
	// records here so ConsumeEnrollToken can run end to end.
	enroll map[string]string
	// keyExpiry stubs the latest live apikey expiry per identity for
	// KeyExpiry, and hasKeys stubs the EXISTS check RotateKey uses to
	// refuse bootstrap identities (no apikeys row).
	keyExpiry map[string]time.Time
	hasKeys   map[string]bool
}

// attachmentRow is one stubbed attachment lookup: the verdict string
// plus the enabled switch.
type attachmentRow struct {
	verdict string
	enabled bool
}

// accessRequestRow is one AccessRequests ticket for the materialiser:
// empty roleID/grants read as NULL.
type accessRequestRow struct {
	groupID     string
	state       string
	principalID string
	roleID      string
	grants      string
	origin      string
}

// roleGroupRow is one grouproles row: the group it lives in and its name.
type roleGroupRow struct {
	groupID string
	name    string
}

// pluginIdentityRow is the plugins row behind a plugin principal.
type pluginIdentityRow struct {
	id   string
	name string
}

func TestPluginNameForIdentity(t *testing.T) {
	db := &recordingDB{pluginByIdentity: map[string]pluginIdentityRow{
		"id-other": {id: "row-other", name: "other"},
	}}
	s := newPluginStore(db, slog.Default())
	if got := s.PluginNameForIdentity(context.Background(), "id-other"); got != "other" {
		t.Errorf("known identity = %q, want other", got)
	}
	if got := s.PluginNameForIdentity(context.Background(), "id-unknown"); got != "" {
		t.Errorf("unknown identity = %q, want none", got)
	}
	if got := s.PluginNameForIdentity(context.Background(), ""); got != "" {
		t.Errorf("empty identity = %q, want none", got)
	}
}

// modulePluginRow is one plugins row for the module-enable path.
type modulePluginRow struct {
	name     string
	handlers string
	roles    string
}

// permRow is one plugins row for the permissions-approve path.
type permRow struct {
	name     string
	identity string
	declared string
	status   string
	proposed string
}

type fakeRow struct {
	scan func(dest ...any) error
}

func (r fakeRow) Scan(dest ...any) error { return r.scan(dest...) }

func (r *recordingDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	r.stmts = append(r.stmts, sql)
	r.args = append(r.args, args)
	tag := pgconn.CommandTag{}
	if strings.HasPrefix(strings.TrimSpace(strings.ToUpper(sql)), "INSERT") {
		tag = pgconn.NewCommandTag("INSERT 0 1")
	}
	return tag, nil
}

func (r *recordingDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	r.stmts = append(r.stmts, sql)
	r.args = append(r.args, args)
	switch {
	case strings.Contains(sql, "SELECT approved, enabled FROM plugins WHERE name"):
		if r.attachmentsMissingColumn {
			return fakeRow{scan: func(dest ...any) error {
				return &pgconn.PgError{Code: "42703", Message: `column "enabled" does not exist`}
			}}
		}
		row, ok := r.attachments[args[0].(string)]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = row.verdict
			*dest[1].(*bool) = row.enabled
			return nil
		}}
	case strings.Contains(sql, "SELECT approved, enabled FROM plugins WHERE identity"):
		if r.attachmentsMissingColumn {
			return fakeRow{scan: func(dest ...any) error {
				return &pgconn.PgError{Code: "42703", Message: `column "enabled" does not exist`}
			}}
		}
		row, ok := r.identityAttachments[args[0].(string)]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = row.verdict
			*dest[1].(*bool) = row.enabled
			return nil
		}}
	case strings.Contains(sql, "from schema_fragments"):
		name := args[0].(string)
		return fakeRow{scan: func(dest ...any) error {
			dsl, ok := r.fragments[name]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*string) = dsl
			return nil
		}}
	case strings.Contains(sql, "FROM workflowstates WHERE ticket_kind"):
		return fakeRow{scan: func(dest ...any) error {
			if len(args) > 0 {
				*dest[0].(*string) = "state-" + args[0].(string)
				return nil
			}
			*dest[0].(*string) = "state-requested"
			return nil
		}}
	case strings.Contains(sql, "FROM tickets t JOIN accessrequests_data"):
		if strings.Contains(sql, "WHERE t.id = $1::uuid") {
			ref := args[0].(string)
			row, ok := r.requests[ref]
			if !ok {
				return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
			}
			return fakeRow{scan: func(dest ...any) error {
				*dest[0].(*string) = ref
				*dest[1].(*string) = row.groupID
				*dest[2].(*string) = row.state
				*dest[3].(*string) = row.principalID
				if row.roleID == "" {
					*dest[4].(*any) = nil
				} else {
					*dest[4].(*any) = row.roleID
				}
				if row.grants == "" {
					*dest[5].(*any) = nil
				} else {
					*dest[5].(*any) = row.grants
				}
				*dest[6].(*string) = row.origin
				return nil
			}}
		}
		if !r.hasOpen {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = r.openRequestID
			*dest[1].(*string) = r.openRequestGrants
			return nil
		}}
	// Only the module-enable lookup (pluginenable.go) selects declared_roles
	// by name. Matching "FROM plugins WHERE name" alone captured three other
	// lookups too (schema approval, trust gate, identity binding) and
	// answered them "no rows", which silently disabled fragment grants in
	// TestFragmentApproval_GrantsDeclaredTables.
	case strings.Contains(sql, "FROM plugins WHERE name") && strings.Contains(sql, "declared_roles"):
		ref := args[0].(string)
		row, ok := r.pluginRows[ref]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = row.name
			*dest[1].(*string) = row.handlers
			*dest[2].(*string) = row.roles
			return nil
		}}
	case strings.Contains(sql, "FROM groups WHERE id"):
		id := args[0].(string)
		if r.groups != nil && !r.groups[id] {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			// pathsOf scans into **string (nullable path), the store
			// into *string.
			switch d := dest[0].(type) {
			case **string:
				*d = &id
			case *string:
				*d = id
			default:
				return fmt.Errorf("unexpected scan target %T", dest[0])
			}
			return nil
		}}
	// NOTE: "FROM plugins WHERE identity" must precede "FROM plugins
	// WHERE id": the latter is a string prefix of the former.
	case strings.Contains(sql, "FROM plugins WHERE identity"):
		ref := args[0].(string)
		row, ok := r.pluginByIdentity[ref]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = row.id
			*dest[1].(*string) = row.name
			return nil
		}}
	case strings.Contains(sql, "FROM plugins WHERE id"):
		if strings.Contains(sql, "declared_roles") {
			ref := args[0].(string)
			row, ok := r.pluginRows[ref]
			if !ok {
				return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
			}
			return fakeRow{scan: func(dest ...any) error {
				*dest[0].(*string) = row.name
				*dest[1].(*string) = row.handlers
				*dest[2].(*string) = row.roles
				return nil
			}}
		}
		id := args[0].(string)
		row, ok := r.permRows[id]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			if strings.Contains(sql, "COALESCE(proposed_schema") {
				*dest[0].(*string) = row.proposed
				return nil
			}
			*dest[0].(*string) = row.name
			*dest[1].(*string) = row.identity
			*dest[2].(*string) = row.declared
			*dest[3].(*string) = row.status
			return nil
		}}
	// Only the fragment-applied re-check selects the row by name with its
	// proposal. Matching on COALESCE(proposed_schema, '') keeps it from
	// capturing the other FROM plugins WHERE name lookups above — the
	// fragment-grant path selects identity and declared_permissions by the
	// same name (see the comment on the declared_roles case).
	case strings.Contains(sql, "FROM plugins WHERE name") && strings.Contains(sql, "COALESCE(proposed_schema"):
		ref := args[0].(string)
		row, ok := r.pluginByName[ref]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "row-" + ref
			*dest[1].(*string) = row.identity
			*dest[2].(*string) = row.status
			*dest[3].(*string) = row.proposed
			*dest[4].(*string) = row.declared
			return nil
		}}
	case strings.Contains(sql, "UPDATE plugins SET status") && strings.Contains(sql, "RETURNING id"):
		// The guarded status flip FragmentApplied and grantDeclared issue.
		// Echo the stubbed row id so the publish carries it; the kinds
		// trace below keeps reporting it as status-flip.
		id := args[0].(string)
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = id
			return nil
		}}
	case strings.Contains(sql, "SELECT EXISTS(SELECT 1 FROM rolepermissions"):
		key := args[1].(string) + "\x00" + args[2].(string)
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*bool) = r.granted[key]
			return nil
		}}
	case strings.Contains(sql, "INSERT INTO plugins"):
		name := args[0].(string)
		if strings.Contains(sql, "enroll_token_hash") && len(args) > 1 {
			if r.enroll == nil {
				r.enroll = map[string]string{}
			}
			if h, ok := args[1].(string); ok {
				r.enroll[name] = h
			}
		}
		if r.upserted == nil {
			r.upserted = map[string]bool{}
		}
		first := !r.upserted[name]
		r.upserted[name] = true
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "row-" + name
			if len(dest) > 1 {
				*dest[1].(*bool) = first
			}
			return nil
		}}
	case strings.Contains(sql, "FROM groups WHERE path"):
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "sys-group"
			return nil
		}}
	case strings.Contains(sql, "FROM grouproles WHERE group_id"):
		role := args[1].(string)
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "role-" + role
			return nil
		}}
	case strings.Contains(sql, "FROM grouproles WHERE id"):
		ref := args[0].(string)
		row, ok := r.roleGroups[ref]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = row.groupID
			*dest[1].(*string) = row.name
			return nil
		}}
	case strings.Contains(sql, "SELECT count(*) FROM memberships"):
		n := r.memberCounts[args[0].(string)]
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*int) = n
			return nil
		}}
	case strings.Contains(sql, "gr.name = 'system_admin'"):
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "role-admin"
			return nil
		}}
	case strings.Contains(sql, "gr.name = $1"):
		role := args[0].(string)
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "role-" + role
			return nil
		}}
	case strings.Contains(sql, "SELECT EXISTS(SELECT 1 FROM apikeys"):
		id := args[0].(string)
		has := true
		if r.hasKeys != nil {
			has = r.hasKeys[id]
		} else if r.keyExpiry != nil {
			_, has = r.keyExpiry[id]
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*bool) = has
			return nil
		}}
	case strings.Contains(sql, "INSERT INTO apikeys"):
		return fakeRow{scan: func(dest ...any) error {
			switch d := dest[0].(type) {
			case *time.Time:
				*d = time.Now().Add(90 * 24 * time.Hour)
			case *string:
				*d = "row-apikey"
			default:
				return fmt.Errorf("unexpected scan target %T", dest[0])
			}
			return nil
		}}
	case strings.Contains(sql, "SELECT expires_at FROM apikeys"):
		id := args[0].(string)
		exp, ok := r.keyExpiry[id]
		if !ok {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			switch d := dest[0].(type) {
			case **time.Time:
				c := exp
				*d = &c
			case *time.Time:
				*d = exp
			default:
				return fmt.Errorf("unexpected scan target %T", dest[0])
			}
			return nil
		}}
	case strings.Contains(sql, "enroll_token_hash") && strings.Contains(sql, "UPDATE plugins"):
		name := args[0].(string)
		hash := args[1].(string)
		if r.enroll == nil || r.enroll[name] == "" || r.enroll[name] != hash {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		r.enroll[name] = ""
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "row-" + name
			return nil
		}}
	default: // disconnect UPDATE ... RETURNING id
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = "row-x"
			return nil
		}}
	}
}

// kinds compresses the SQL log into a readable trace.
func (r *recordingDB) kinds() []string {
	out := make([]string, len(r.stmts))
	for i, s := range r.stmts {
		switch {
		case strings.Contains(s, "INSERT INTO plugins"):
			out[i] = "upsert"
		case strings.Contains(s, "INSERT INTO apikeys"):
			out[i] = "apikey-insert"
		case strings.Contains(s, "UPDATE apikeys SET expires_at"):
			out[i] = "apikey-expire"
		case strings.Contains(s, "SELECT EXISTS(SELECT 1 FROM apikeys"):
			out[i] = "apikey-exists"
		case strings.Contains(s, "SELECT expires_at FROM apikeys"):
			out[i] = "apikey-expiry-lookup"
		case strings.Contains(s, "enroll_token_hash") && strings.Contains(s, "UPDATE plugins"):
			out[i] = "enroll-consume"
		case strings.Contains(s, "INSERT INTO pluginhealth"):
			out[i] = "health"
		case strings.Contains(s, "SET connected = false"):
			out[i] = "disconnect"
		case strings.Contains(s, "SET last_seen_at"):
			out[i] = "heartbeat"
		case strings.Contains(s, "from schema_fragments"):
			out[i] = "fragment-lookup"
		case strings.Contains(s, "INSERT INTO grouproles"):
			out[i] = "ensure-role"
		case strings.Contains(s, "INSERT INTO memberships"):
			out[i] = "ensure-membership"
		case strings.Contains(s, "UPDATE users SET permission_version"):
			out[i] = "bump-version"
		case strings.Contains(s, "INSERT INTO rolepermissions"):
			out[i] = "grant"
		case strings.Contains(s, "SELECT EXISTS(SELECT 1 FROM rolepermissions"):
			out[i] = "perm-check"
		case strings.Contains(s, "FROM workflowstates WHERE ticket_kind"):
			out[i] = "state-lookup"
		case strings.Contains(s, "FROM tickets t JOIN accessrequests_data"):
			out[i] = "access-request-lookup"
		case strings.Contains(s, "INSERT INTO tickets"):
			out[i] = "ticket-insert"
		case strings.Contains(s, "INSERT INTO accessrequests_data"):
			out[i] = "request-insert"
		case strings.Contains(s, "UPDATE accessrequests_data"):
			out[i] = "request-update"
		case strings.Contains(s, "INSERT INTO ticketcomments"):
			out[i] = "comment-insert"
		case strings.Contains(s, "UPDATE plugins SET status_message"):
			out[i] = "status-message"
		case strings.Contains(s, "UPDATE grouproles SET template"):
			out[i] = "role-template-sync"
		case strings.Contains(s, "DELETE FROM rolepermissions"):
			out[i] = "rules-reset"
		case strings.Contains(s, "FROM plugins WHERE id"):
			out[i] = "plugin-lookup"
		case strings.Contains(s, "UPDATE plugins SET status"):
			out[i] = "status-flip"
		case strings.Contains(s, "FROM groups WHERE path"):
			out[i] = "group-lookup"
		case strings.Contains(s, "FROM grouproles WHERE group_id"),
			strings.Contains(s, "gr.name = 'system_admin'"),
			strings.Contains(s, "gr.name = $1"):
			out[i] = "role-lookup"
		case strings.Contains(s, "UPDATE tickets SET state_id"):
			out[i] = "ticket-state-move"
		case strings.Contains(s, "pg_notify"):
			// eventbus.Notify: the event type rides in the payload arg.
			payload := ""
			if len(r.args[i]) == 2 {
				payload, _ = r.args[i][1].(string)
			}
			switch {
			case strings.Contains(payload, "plugins.inserted"):
				out[i] = "event:inserted"
			case strings.Contains(payload, "plugins.updated"):
				out[i] = "event:updated"
			default:
				out[i] = "event:?"
			}
		default:
			out[i] = "other"
		}
	}
	return out
}

func traceEquals(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestPluginStore_TakeoverOrdering is the correctness core: an
// exclusive takeover delivers the displaced connection's Disconnected
// AFTER the replacement's Registered. The stale disconnect must not
// flip the row to disconnected under the live replacement.
func TestPluginStore_TakeoverOrdering(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	s.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git", Version: "1"})
	s.Registered(engine.PluginRegistration{PluginID: "c2", Name: "git", Version: "2"}) // takeover
	s.Disconnected("c1")                                                               // displaced session's late cleanup

	// Each registration ensures the per-plugin principal (group lookup,
	// role, role lookup) before the row upsert.
	want := []string{
		"group-lookup", "ensure-role", "role-lookup", "upsert", "event:inserted",
		"group-lookup", "ensure-role", "role-lookup", "upsert", "event:updated",
	}
	if got := db.kinds(); !traceEquals(got, want) {
		t.Fatalf("SQL after takeover = %v, want %v (no disconnect)", got, want)
	}

	// The live replacement disconnecting for real does flip the row and
	// publishes an update event.
	s.Disconnected("c2")
	want = append(want, "disconnect", "event:updated")
	if got := db.kinds(); !traceEquals(got, want) {
		t.Fatalf("SQL after real disconnect = %v, want %v", got, want)
	}
	if last := db.args[len(db.args)-2]; last[0] != "git" {
		t.Errorf("disconnect keyed on %v, want git", last[0])
	}
}

// TestPluginStore_Heartbeat: a beat from the current registrant
// stamps the row without publishing an event; a displaced session's
// late beat and a beat from a never-registered connection touch nothing.
func TestPluginStore_Heartbeat(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	s.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})
	s.Registered(engine.PluginRegistration{PluginID: "c2", Name: "git"}) // takeover

	s.Heartbeat("c2", nil)         // live replacement
	s.Heartbeat("c1", nil)         // displaced — must not refresh the row
	s.Heartbeat("never-seen", nil) // anonymous — no-op

	want := []string{
		"group-lookup", "ensure-role", "role-lookup", "upsert", "event:inserted",
		"group-lookup", "ensure-role", "role-lookup", "upsert", "event:updated",
		"heartbeat",
	}
	if got := db.kinds(); !traceEquals(got, want) {
		t.Fatalf("SQL = %v, want %v — one heartbeat write, no heartbeat event", got, want)
	}
	// Heartbeat statement carries the plugin name.
	found := false
	for i, k := range db.kinds() {
		if k == "heartbeat" && db.args[i][0] == "git" {
			found = true
		}
	}
	if !found {
		t.Errorf("heartbeat not keyed on git: %v", db.args)
	}
}

func f64(v float64) *float64 { return &v }
func i64(v int64) *int64     { return &v }

// TestPluginStore_HealthIngestion: a heartbeat carrying health
// writes one pluginhealth row per reported metric with distinct
// timestamps (the series PK is recorded_at alone); partial payloads
// write partial rows; a displaced session's payload writes nothing.
func TestPluginStore_HealthIngestion(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	s.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})
	base := len(db.stmts) // skip upsert + event

	// Both metrics → last_seen UPDATE + two INSERTs.
	s.Heartbeat("c1", &pluginproto.Heartbeat{CPUPercent: f64(12.5), RSSBytes: i64(42_000_000)})
	got := db.kinds()[base:]
	want := []string{"heartbeat", "health", "health"}
	if !traceEquals(got, want) {
		t.Fatalf("SQL = %v, want %v", got, want)
	}
	cpuArgs, rssArgs := db.args[base+1], db.args[base+2]
	if cpuArgs[1] != "git" || cpuArgs[2] != "cpu" || cpuArgs[3] != 12.5 {
		t.Errorf("cpu insert args = %v", cpuArgs)
	}
	if rssArgs[2] != "rss" || rssArgs[3] != float64(42_000_000) {
		t.Errorf("rss insert args = %v", rssArgs)
	}
	t0, ok0 := cpuArgs[0].(time.Time)
	t1, ok1 := rssArgs[0].(time.Time)
	if !ok0 || !ok1 || !t1.After(t0) {
		t.Errorf("timestamps not distinct ascending: %v vs %v", cpuArgs[0], rssArgs[0])
	}

	// RSS-only → one INSERT.
	base = len(db.stmts)
	s.Heartbeat("c1", &pluginproto.Heartbeat{RSSBytes: i64(1)})
	if got := db.kinds()[base:]; !traceEquals(got, []string{"heartbeat", "health"}) {
		t.Fatalf("partial payload SQL = %v", got)
	}

	// Displaced session's health must not be recorded.
	s.Registered(engine.PluginRegistration{PluginID: "c2", Name: "git"}) // takeover
	base = len(db.stmts)
	s.Heartbeat("c1", &pluginproto.Heartbeat{CPUPercent: f64(99)})
	if got := db.kinds()[base:]; len(got) != 0 {
		t.Fatalf("displaced heartbeat wrote SQL: %v", got)
	}
}

// TestPluginStore_GPUIngestion: one beat carrying two cards writes
// ten rows — five metrics per card, each named gpu.<slug>.<field> — with
// ascending timestamps across the whole beat. An unnamed card writes
// nothing (no slug, no series key); past the cap the beat truncates with
// the first cards kept.
func TestPluginStore_GPUIngestion(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	s.Registered(engine.PluginRegistration{PluginID: "c1", Name: "mci"})
	base := len(db.stmts) // skip upsert + event

	card := func(name string, util float64) pluginproto.GPUHealth {
		return pluginproto.GPUHealth{Name: name, UtilPct: util,
			MemUsedMB: 15234, MemTotalMB: 16384, TempC: 71, PowerW: 148}
	}
	s.Heartbeat("c1", &pluginproto.Heartbeat{GPUs: []pluginproto.GPUHealth{
		card("rtx_5060_ti", 94), card("gtx_1660", 12),
	}})
	kinds := db.kinds()[base:]
	if len(kinds) != 11 {
		t.Fatalf("SQL = %v, want heartbeat + 10 health rows", kinds)
	}
	if kinds[0] != "heartbeat" {
		t.Fatalf("SQL[0] = %v, want heartbeat first", kinds[0])
	}
	wantMetrics := []string{
		"gpu.rtx_5060_ti.util_pct", "gpu.rtx_5060_ti.mem_used_mb",
		"gpu.rtx_5060_ti.mem_total_mb", "gpu.rtx_5060_ti.temp_c",
		"gpu.rtx_5060_ti.power_w",
		"gpu.gtx_1660.util_pct", "gpu.gtx_1660.mem_used_mb",
		"gpu.gtx_1660.mem_total_mb", "gpu.gtx_1660.temp_c",
		"gpu.gtx_1660.power_w",
	}
	var prev time.Time
	for i, want := range wantMetrics {
		args := db.args[base+1+i]
		if args[1] != "mci" || args[2] != want {
			t.Errorf("row %d = (%v, %v), want (mci, %s)", i, args[1], args[2], want)
		}
		ts, ok := args[0].(time.Time)
		if !ok || !ts.After(prev) {
			t.Errorf("row %d timestamp not ascending: %v after %v", i, args[0], prev)
		}
		prev = ts
	}
	if db.args[base+1][3] != 94.0 {
		t.Errorf("util value = %v, want 94", db.args[base+1][3])
	}

	// Unnamed card: no rows, but the beat itself still stamps.
	base = len(db.stmts)
	s.Heartbeat("c1", &pluginproto.Heartbeat{GPUs: []pluginproto.GPUHealth{card("", 50)}})
	if got := db.kinds()[base:]; !traceEquals(got, []string{"heartbeat"}) {
		t.Fatalf("unnamed card SQL = %v, want heartbeat only", got)
	}
}

// TestPluginStore_UnknownDisconnectIsNoop: connections that never
// announced a name (plain GraphQL subscribers with a pluginID from an
// anonymous register frame) must not touch the table on disconnect.
func TestPluginStore_UnknownDisconnectIsNoop(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	s.Disconnected("never-seen")
	if len(db.stmts) != 0 {
		t.Fatalf("unexpected SQL: %v", db.stmts)
	}
}

// TestPluginStore_HandlersMarshalled: nil and populated handler
// lists both land as valid JSON arrays for the jsonb column.
func TestPluginStore_HandlersMarshalled(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	s.Registered(engine.PluginRegistration{PluginID: "c1", Name: "wiki"})
	s.Registered(engine.PluginRegistration{PluginID: "c2", Name: "git", Handlers: []string{"git.read", "git.write"}})

	upserts := upsertArgs(db)
	if len(upserts) != 2 {
		t.Fatalf("want 2 upserts, got %d (%v)", len(upserts), db.kinds())
	}
	if got := string(upserts[0][3].([]byte)); got != "[]" {
		t.Errorf("nil handlers marshalled as %q, want []", got)
	}
	if got := string(upserts[1][3].([]byte)); got != `["git.read","git.write"]` {
		t.Errorf("handlers marshalled as %q", got)
	}
}

// upsertArgs returns the arg slices of every plugins upsert, in order.
func upsertArgs(db *recordingDB) [][]any {
	var out [][]any
	for i, s := range db.stmts {
		if strings.Contains(s, "INSERT INTO plugins") {
			out = append(out, db.args[i])
		}
	}
	return out
}

// TestPluginStore_ConfigPluginWins is the ownership property: the
// plugin is the authority on its config, the server only caches. A new
// announcement (normally a plugin update) overwrites the cached schema
// and values wholesale — the server never merges — and a schema-less
// plugin leaves the columns NULL.
func TestPluginStore_ConfigPluginWins(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "ears",
		ConfigSchema: json.RawMessage(`[{"name":"EARS_MODEL_DIR","type":"string"}]`),
		Config:       json.RawMessage(`{"EARS_MODEL_DIR":"/old"}`),
	})
	s.Registered(engine.PluginRegistration{
		PluginID: "c2", Name: "ears",
		ConfigSchema: json.RawMessage(`[{"name":"EARS_MODEL_DIR","type":"string"},{"name":"EARS_CONCURRENCY","type":"int"}]`),
		Config:       json.RawMessage(`{"EARS_MODEL_DIR":"/new","EARS_CONCURRENCY":2}`),
	})

	upserts := upsertArgs(db)
	if len(upserts) < 2 {
		t.Fatalf("want 2 upserts, got %d", len(upserts))
	}
	// config_schema is arg 8, config is arg 9 (0-indexed) of the upsert.
	if got, _ := upserts[0][8].(string); got != `[{"name":"EARS_MODEL_DIR","type":"string"}]` {
		t.Errorf("first config_schema = %v", upserts[0][8])
	}
	if got := string(upserts[1][8].(string)); got != `[{"name":"EARS_MODEL_DIR","type":"string"},{"name":"EARS_CONCURRENCY","type":"int"}]` {
		t.Errorf("updated config_schema not overwritten: %v", upserts[1][8])
	}
	if got := string(upserts[1][9].([]byte)); got != `{"EARS_MODEL_DIR":"/new","EARS_CONCURRENCY":2}` {
		t.Errorf("updated config not overwritten: %v", upserts[1][9])
	}

	s.Registered(engine.PluginRegistration{PluginID: "c3", Name: "chat"})
	upserts = upsertArgs(db)
	if len(upserts) != 3 {
		t.Fatalf("want 3 upserts, got %d", len(upserts))
	}
	if upserts[2][8] != nil || upserts[2][9] != nil || upserts[2][10] != nil {
		t.Errorf("schema-less plugin wrote config columns: %v %v %v", upserts[2][8], upserts[2][9], upserts[2][10])
	}
}

// TestPluginStore_MergedSwitch: the operator switch lives on the
// merged row, so the announcement upsert never touches it (no roster to
// re-read), and SetEnabled flips one row by id with the update event the
// cards are subscribed to.
func TestPluginStore_MergedSwitch(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	s.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})
	upsert := ""
	for _, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO plugins") {
			upsert = st
		}
	}
	if upsert == "" {
		t.Fatal("no plugins upsert was issued")
	}
	if strings.Contains(upsert, "FROM plugins") || strings.Contains(upsert, "UPDATE plugins") {
		t.Errorf("announcement reaches for the legacy roster: %s", upsert)
	}
	if strings.Contains(upsert, "enabled") {
		t.Errorf("announcement touches the operator switch: %s", upsert)
	}

	name, found, err := s.SetEnabled(context.Background(), "row-1", false)
	if err != nil || !found {
		t.Fatalf("SetEnabled = (%v, %v, %v), want (name, true, nil)", name, found, err)
	}
	joined := strings.Join(db.stmts, "\n")
	for _, want := range []string{
		"UPDATE plugins SET enabled = $2 WHERE id = $1::uuid RETURNING id, name",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("SetEnabled trace missing %q:\n%s", want, joined)
		}
	}
	// The event type rides the pg_notify payload arg, not the statement.
	if kinds := db.kinds(); len(kinds) == 0 || kinds[len(kinds)-1] != "event:updated" {
		t.Errorf("SetEnabled trace = %v, want trailing event:updated", kinds)
	}
}

// TestPluginStore_DeclaredRolesStored pins the roles half of the
// announcement: the register frame's templates land on the row as
// declared_roles, overwritten wholesale like every other
// plugin-authored column.
func TestPluginStore_DeclaredRolesStored(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	s.Registered(engine.PluginRegistration{PluginID: "c1", Name: "accounting", Roles: []pluginproto.RoleTemplate{
		{Name: "accounting_user", Grants: []pluginproto.Grant{{Resource: "invoices", Action: "read"}}},
	}})
	upserts := upsertArgs(db)
	if len(upserts) != 1 {
		t.Fatalf("want 1 upsert, got %d", len(upserts))
	}
	// declared_roles is the last upsert arg (appended after
	// declared_permissions, so earlier positions never shift).
	raw, _ := upserts[0][len(upserts[0])-1].([]byte)
	if got := string(raw); !strings.Contains(got, "accounting_user") {
		t.Errorf("declared_roles = %q, want the template", got)
	}
}

// TestPluginStore_FilesPluginAccessRequest pins the server-files-the-
// request rule: a registration that computes needs-permissions files one
// open AccessRequests ticket in the system group with grants = declared
// minus granted, and the row's status_message carries the ticket id.
func TestPluginStore_FilesPluginAccessRequest(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "git", Identity: "user-git",
		Permissions: []pluginproto.Grant{{Resource: "tickets", Action: "read"}},
	})
	kinds := db.kinds()
	for _, want := range []string{"ticket-insert", "request-insert", "status-message"} {
		found := false
		for _, k := range kinds {
			if k == want {
				found = true
			}
		}
		if !found {
			t.Errorf("trace = %v, want %q", kinds, want)
		}
	}
	upserts := upsertArgs(db)
	if len(upserts) != 1 {
		t.Fatalf("want 1 upsert, got %d", len(upserts))
	}
	// status is arg 5 of the upsert: needs-permissions until approved.
	if got, _ := upserts[0][5].(string); got != engine.StatusNeedsPermissions {
		t.Errorf("status = %v, want needs-permissions", upserts[0][5])
	}
}

// TestPluginStore_ReRegisterDedupsRequest pins the dedup: re-registering
// with the same manifest leaves an open request with the same grants
// alone — no second ticket — while a changed manifest updates the grant
// set and gets a comment.
func TestPluginStore_ReRegisterDedupsRequest(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	reg := func() engine.PluginRegistration {
		return engine.PluginRegistration{
			PluginID: "c1", Name: "git", Identity: "user-git",
			Permissions: []pluginproto.Grant{{Resource: "tickets", Action: "read"}},
		}
	}
	s.Registered(reg())
	base := len(db.stmts)

	// Same grants open: no second ticket, no update, no comment.
	db.hasOpen = true
	db.openRequestID = "req-1"
	db.openRequestGrants = `[{"resource":"tickets","action":"read"}]`
	s.Registered(reg())
	for _, k := range db.kinds()[base:] {
		if k == "ticket-insert" || k == "request-update" || k == "comment-insert" {
			t.Errorf("same-content re-register wrote %q: %v", k, db.kinds()[base:])
		}
	}

	// Changed manifest: the open request is updated and commented.
	base = len(db.stmts)
	db.openRequestGrants = `[{"resource":"other","action":"read"}]`
	s.Registered(reg())
	kinds := db.kinds()[base:]
	has := func(w string) bool {
		for _, k := range kinds {
			if k == w {
				return true
			}
		}
		return false
	}
	if !has("request-update") || !has("comment-insert") {
		t.Errorf("changed-manifest trace = %v, want request-update + comment-insert", kinds)
	}
	if has("ticket-insert") {
		t.Errorf("changed-manifest filed a second ticket: %v", kinds)
	}
}

// TestPluginStore_AttachmentForName pins the one attachment answer:
// enabled+approved reads {approved, true}, disabled+approved reads
// {approved, false}, no row reads {pending, true}, and a missing
// column reads {approved, true}.
func TestPluginStore_AttachmentForName(t *testing.T) {
	db := &recordingDB{
		attachments: map[string]attachmentRow{
			"git":  {verdict: "approved", enabled: true},
			"wiki": {verdict: "approved", enabled: false},
		},
	}
	s := newPluginStore(db, slog.Default())

	if got := s.AttachmentForName("git"); got.Approval != engine.ApprovalApproved || !got.Enabled {
		t.Errorf("git = %+v, want {approved, true}", got)
	}
	if got := s.AttachmentForName("wiki"); got.Approval != engine.ApprovalApproved || got.Enabled {
		t.Errorf("wiki = %+v, want {approved, false}", got)
	}
	if got := s.AttachmentForName("missing"); got.Approval != engine.ApprovalPending || !got.Enabled {
		t.Errorf("missing = %+v, want {pending, true}", got)
	}

	missingCol := &recordingDB{attachmentsMissingColumn: true}
	sMissing := newPluginStore(missingCol, slog.Default())
	if got := sMissing.AttachmentForName("git"); got.Approval != engine.ApprovalApproved || !got.Enabled {
		t.Errorf("column missing = %+v, want {approved, true}", got)
	}
}

// TestPluginStore_IssueEnrollToken pins the mint rule: the upsert stores
// the token's hash (never the raw token) with a 24h expiry, creating a
// pending row when the name is new and leaving the operator-owned
// columns alone on conflict.
func TestPluginStore_IssueEnrollToken(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	token, err := s.IssueEnrollToken(context.Background(), "remote-git")
	if err != nil || token == "" {
		t.Fatalf("IssueEnrollToken = %q, %v; want a token", token, err)
	}
	var upsert string
	var upsertArgs []any
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO plugins") && strings.Contains(st, "enroll_token_hash") {
			upsert = st
			upsertArgs = db.args[i]
		}
	}
	if upsert == "" {
		t.Fatalf("no enrol upsert issued: %v", db.stmts)
	}
	for _, want := range []string{"enroll_token_hash", "enroll_expires_at", "24 hours", "ON CONFLICT (name)"} {
		if !strings.Contains(upsert, want) {
			t.Errorf("enrol upsert missing %q:\n%s", want, upsert)
		}
	}
	if strings.Contains(upsert, "approved =") || strings.Contains(upsert, "enabled =") {
		t.Errorf("enrol upsert touches operator-owned columns:\n%s", upsert)
	}
	// The raw token never reaches SQL; the stored hash does.
	for _, a := range upsertArgs {
		if s, ok := a.(string); ok && s == token {
			t.Errorf("raw enrol token stored in SQL args")
		}
	}
	if got := db.enroll["remote-git"]; got == "" {
		t.Fatal("recorder kept no enrol hash")
	} else if got != auth.HashAPIKey(token) {
		t.Errorf("stored hash = %q, want HashAPIKey(token)", got)
	}
	if _, err := s.IssueEnrollToken(context.Background(), ""); err == nil {
		t.Error("IssueEnrollToken(\"\") = nil, want an error")
	}
}

// TestPluginStore_ConsumeEnrollToken pins the single-use rule: the
// first consume with the issued token clears both columns in the same
// statement that checks them, and a reuse (or an unknown token) is
// refused with no row touched beyond the failed check.
func TestPluginStore_ConsumeEnrollToken(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())

	token, err := s.IssueEnrollToken(context.Background(), "remote-git")
	if err != nil {
		t.Fatalf("IssueEnrollToken: %v", err)
	}
	ok, err := s.ConsumeEnrollToken(context.Background(), "remote-git", token)
	if err != nil || !ok {
		t.Fatalf("ConsumeEnrollToken(valid) = %v, %v; want true, nil", ok, err)
	}
	var consume string
	for _, st := range db.stmts {
		if strings.Contains(st, "enroll_token_hash") && strings.Contains(st, "UPDATE plugins") {
			consume = st
		}
	}
	for _, want := range []string{
		"SET enroll_token_hash = NULL, enroll_expires_at = NULL",
		"enroll_expires_at > now()",
	} {
		if !strings.Contains(consume, want) {
			t.Errorf("consume statement missing %q:\n%s", want, consume)
		}
	}
	// Reuse of the same token is refused.
	if ok, _ := s.ConsumeEnrollToken(context.Background(), "remote-git", token); ok {
		t.Error("ConsumeEnrollToken(reuse) = true, want false — a token works exactly once")
	}
	// Unknown names and empty tokens are refused without an error.
	if ok, _ := s.ConsumeEnrollToken(context.Background(), "missing", token); ok {
		t.Error("ConsumeEnrollToken(unknown name) = true, want false")
	}
	if ok, _ := s.ConsumeEnrollToken(context.Background(), "remote-git", ""); ok {
		t.Error("ConsumeEnrollToken(empty token) = true, want false")
	}
	// An expired token is refused: the row still carries a hash, but the
	// expiry check fails. Model it by re-issuing into a fresh store whose
	// consume path always reports no rows.
	expired := &recordingDB{}
	se := newPluginStore(expired, slog.Default())
	tok, _ := se.IssueEnrollToken(context.Background(), "old-plug")
	expired.enroll["old-plug"] = "" // simulate the expiry check failing
	if ok, _ := se.ConsumeEnrollToken(context.Background(), "old-plug", tok); ok {
		t.Error("ConsumeEnrollToken(expired) = true, want false")
	}
}

// TestPluginStore_RotateKey pins the rotation rule: one INSERT for the
// fresh enrolled key and one UPDATE moving the old keys' expiry to ten
// minutes out, and a bootstrap identity (no apikeys row) is refused
// with errPluginNoStoredKey.
func TestPluginStore_RotateKey(t *testing.T) {
	db := &recordingDB{hasKeys: map[string]bool{"user-1": true}}
	s := newPluginStore(db, slog.Default())

	raw, expires, err := s.RotateKey(context.Background(), "user-1")
	if err != nil || raw == "" {
		t.Fatalf("RotateKey = %q, %v; want a key", raw, err)
	}
	if time.Until(expires) < 89*24*time.Hour || time.Until(expires) > 91*24*time.Hour {
		t.Errorf("new key expires in %v, want ~90 days", time.Until(expires))
	}
	kinds := db.kinds()
	has := func(w string) bool {
		for _, k := range kinds {
			if k == w {
				return true
			}
		}
		return false
	}
	if !has("apikey-insert") || !has("apikey-expire") {
		t.Errorf("rotate trace = %v, want apikey-insert + apikey-expire", kinds)
	}
	joined := strings.Join(db.stmts, "\n")
	for _, want := range []string{"interval '90 days'", "interval '10 minutes'", "'enrolled'"} {
		if !strings.Contains(joined, want) {
			t.Errorf("rotate SQL missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, raw) {
		t.Error("raw rotated key appears in SQL; only its hash may be stored")
	}

	// A bootstrap identity has no apikeys row: nothing to rotate.
	boot := &recordingDB{hasKeys: map[string]bool{"user-boot": false}}
	sb := newPluginStore(boot, slog.Default())
	if _, _, err := sb.RotateKey(context.Background(), "user-boot"); err != errPluginNoStoredKey {
		t.Errorf("RotateKey(bootstrap) = %v, want errPluginNoStoredKey", err)
	}

	// KeyExpiry: a stored expiry reads back, a bootstrap identity reads absent.
	expAt := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	db.keyExpiry = map[string]time.Time{"user-1": expAt}
	if got, ok := s.KeyExpiry(context.Background(), "user-1"); !ok || got.IsZero() {
		t.Errorf("KeyExpiry(stored) = %v, %v; want the expiry", got, ok)
	}
	if _, ok := sb.KeyExpiry(context.Background(), "user-boot"); ok {
		t.Error("KeyExpiry(bootstrap) = true, want false — in-memory keys are never rotated")
	}
}

// TestPluginStore_NeedsSchemaStillFilesAccessRequest pins that a missing
// grant is requested whatever the schema says: an unapplied fragment records
// needs-schema, files exactly one request carrying the missing grants, and
// never touches the row's status_message; an identical re-registration files
// no second request; a registration whose grants are held files none.
func TestPluginStore_NeedsSchemaStillFilesAccessRequest(t *testing.T) {
	count := func(kinds []string, want string) int {
		n := 0
		for _, k := range kinds {
			if k == want {
				n++
			}
		}
		return n
	}
	reg := func() engine.PluginRegistration {
		return engine.PluginRegistration{
			PluginID: "c1", Name: "auth", Identity: "user-auth", Schema: proposal,
			Permissions: []pluginproto.Grant{{Resource: "groupmappings", Action: "read"}},
		}
	}

	db := &recordingDB{} // no fragment applied, nothing granted
	s := newPluginStore(db, quiet())
	s.Registered(reg())
	kinds := db.kinds()
	if status, _ := upsertStatusAndSchema(t, db); status != engine.StatusNeedsSchema {
		t.Errorf("status = %q, want needs-schema", status)
	}
	if n := count(kinds, "ticket-insert"); n != 1 {
		t.Errorf("ticket-insert count = %d, want 1: %v", n, kinds)
	}
	if n := count(kinds, "request-insert"); n != 1 {
		t.Errorf("request-insert count = %d, want 1: %v", n, kinds)
	}
	if n := count(kinds, "status-message"); n != 0 {
		t.Errorf("status-message updated under needs-schema: %v", kinds)
	}
	var missing string
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO accessrequests_data") {
			missing = string(fmt.Sprint(db.args[i][2]))
		}
	}
	if !strings.Contains(missing, "groupmappings") {
		t.Errorf("request grants = %q, want the missing grant", missing)
	}

	// Identical second registration: the open request is the same content.
	base := len(db.stmts)
	db.hasOpen = true
	db.openRequestID = "req-1"
	db.openRequestGrants = `[{"resource":"groupmappings","action":"read"}]`
	s.Registered(reg())
	for _, k := range db.kinds()[base:] {
		if k == "ticket-insert" || k == "request-insert" || k == "status-message" {
			t.Errorf("second registration wrote %q: %v", k, db.kinds()[base:])
		}
	}

	// Every grant held: no request at all.
	held := &recordingDB{granted: map[string]bool{"groupmappings\x00read": true}}
	hs := newPluginStore(held, quiet())
	hs.Registered(reg())
	for _, k := range held.kinds() {
		if k == "ticket-insert" || k == "request-insert" {
			t.Errorf("satisfied registration filed a request: %v", held.kinds())
		}
	}
}
