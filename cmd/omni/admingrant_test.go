package main

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// grantUser is one users row the fake holds.
type grantUser struct {
	id   string
	kind string
}

// grantDB is a canned adminAuditDB for the admin-grant path: users by
// email, one root group, roles by group and name, a memberships set, a
// signup-rules map, and the audit actions written.
type grantDB struct {
	users       map[string]grantUser // email → row
	groups      map[string]string    // path → id
	roles       map[string]string    // group id + "/" + name → role id
	memberships map[string]bool      // user/group/role
	rules       map[string]string    // group id + "/" + domain + "/" + effect → role id
	bumped      []string             // user ids version-bumped, in order
	actions     []string             // audited actions
	messages    []string             // audited messages
	queries     []string
	execs       []string
}

func newGrantDB() *grantDB {
	return &grantDB{
		users:       map[string]grantUser{},
		groups:      map[string]string{"system": "g-system"},
		roles:       map[string]string{"g-system/system_admin": "r-admin"},
		memberships: map[string]bool{},
		rules:       map[string]string{},
	}
}

type grantRow struct {
	scan func(dest ...any) error
}

func (r grantRow) Scan(dest ...any) error { return r.scan(dest...) }

func grantRowOf(vals ...any) pgx.Row {
	return grantRow{scan: func(dest ...any) error {
		for i := range dest {
			if i >= len(vals) {
				break
			}
			switch d := dest[i].(type) {
			case *string:
				*d, _ = vals[i].(string)
			case *int:
				*d, _ = vals[i].(int)
			}
		}
		return nil
	}}
}

func grantRowErr(err error) pgx.Row {
	return grantRow{scan: func(...any) error { return err }}
}

func (s *grantDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	s.execs = append(s.execs, sql)
	switch {
	case strings.Contains(sql, "INTO memberships"):
		s.memberships[args[0].(string)+"/"+args[1].(string)+"/"+args[2].(string)] = true
	case strings.Contains(sql, "UPDATE users SET permission_version"):
		s.bumped = append(s.bumped, args[0].(string))
	case strings.Contains(sql, "INTO signuprules"):
		s.rules[args[0].(string)+"/"+args[1].(string)+"/allow"] = args[2].(string)
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (s *grantDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	s.queries = append(s.queries, sql)
	switch {
	case strings.Contains(sql, "INSERT INTO auditevents"):
		// auditAdmin's trail insert: the action is the fourth argument,
		// the message the eighth.
		if len(args) > 7 {
			if a, ok := args[3].(string); ok {
				s.actions = append(s.actions, a)
			}
			if m, ok := args[7].(string); ok {
				s.messages = append(s.messages, m)
			}
		}
		return grantRowOf("audit-1")
	case strings.Contains(sql, "FROM users"):
		u, ok := s.users[args[0].(string)]
		if !ok {
			return grantRowErr(pgx.ErrNoRows)
		}
		return grantRowOf(u.id, u.kind)
	case strings.Contains(sql, "FROM groups"):
		id, ok := s.groups["system"]
		if !ok {
			return grantRowErr(pgx.ErrNoRows)
		}
		return grantRowOf(id)
	case strings.Contains(sql, "FROM grouproles"):
		id, ok := s.roles[args[0].(string)+"/"+args[1].(string)]
		if !ok {
			return grantRowErr(pgx.ErrNoRows)
		}
		return grantRowOf(id)
	case strings.Contains(sql, "FROM memberships"):
		if s.memberships[args[0].(string)+"/"+args[1].(string)+"/"+args[2].(string)] {
			return grantRowOf(1)
		}
		return grantRowErr(pgx.ErrNoRows)
	default:
		// eventbus.Notify's pg_notify exec goes through Exec, not here.
		return grantRowErr(pgx.ErrNoRows)
	}
}

// wrote reports whether any membership, rule, bump or audit was written.
func (s *grantDB) wrote() bool {
	return len(s.memberships) != 0 || len(s.rules) != 0 || len(s.bumped) != 0 || len(s.actions) != 0
}

func TestEnsureOperatorGrantsHuman(t *testing.T) {
	db := newGrantDB()
	db.users["alice@example.com"] = grantUser{id: "u-alice", kind: "human"}
	outcome, err := ensureOperator(context.Background(), db, "Alice@Example.COM")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if outcome != grantMembership {
		t.Errorf("outcome = %q, want membership", outcome)
	}
	if len(db.memberships) != 1 || !db.memberships["u-alice/g-system/r-admin"] {
		t.Errorf("memberships = %v, want exactly u-alice/g-system/r-admin", db.memberships)
	}
	if len(db.bumped) != 1 || db.bumped[0] != "u-alice" {
		t.Errorf("bumped = %v, want [u-alice] (cached permissions go stale)", db.bumped)
	}
	if len(db.actions) != 1 || db.actions[0] != "admin.grant" {
		t.Errorf("audited %v, want [admin.grant]", db.actions)
	}
	if len(db.messages) != 1 || !strings.Contains(db.messages[0], "alice@example.com") {
		t.Errorf("audit message %q must name the user", db.messages[0])
	}
	if len(db.rules) != 0 {
		t.Errorf("an existing user must gain a membership, not a rule: %v", db.rules)
	}
}

func TestEnsureOperatorSecondRunChangesNothing(t *testing.T) {
	db := newGrantDB()
	db.users["alice@example.com"] = grantUser{id: "u-alice", kind: "human"}
	ctx := context.Background()
	if _, err := ensureOperator(ctx, db, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	outcome, err := ensureOperator(ctx, db, "alice@example.com")
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if outcome != grantMembership {
		t.Errorf("outcome = %q, want membership", outcome)
	}
	if len(db.memberships) != 1 {
		t.Errorf("memberships after re-run = %v, want still one", db.memberships)
	}
	if len(db.bumped) != 1 {
		t.Errorf("re-run must not bump again (bumped %v)", db.bumped)
	}
}

func TestEnsureOperatorRefusesNonHuman(t *testing.T) {
	for _, kind := range []string{"service", "plugin"} {
		db := newGrantDB()
		db.users["robot@example.com"] = grantUser{id: "u-robot", kind: kind}
		outcome, err := ensureOperator(context.Background(), db, "robot@example.com")
		if outcome != grantRefused {
			t.Errorf("%s: outcome = %q, want refused", kind, outcome)
		}
		if err == nil {
			t.Errorf("%s: want an error, got nil", kind)
		}
		if db.wrote() {
			t.Errorf("%s: a membership, rule, bump or audit was written (memberships %v rules %v bumped %v actions %v)",
				kind, db.memberships, db.rules, db.bumped, db.actions)
		}
	}
}

func TestEnsureOperatorEnsuresRule(t *testing.T) {
	db := newGrantDB()
	ctx := context.Background()
	outcome, err := ensureOperator(ctx, db, "bob@example.com")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if outcome != grantSignupRule {
		t.Errorf("outcome = %q, want rule", outcome)
	}
	if len(db.rules) != 1 || db.rules["g-system/bob@example.com/allow"] != "r-admin" {
		t.Errorf("rules = %v, want one allow for bob@example.com on system/system_admin", db.rules)
	}
	if len(db.memberships) != 0 || len(db.bumped) != 0 {
		t.Errorf("an unknown address gains a rule, not a membership (memberships %v bumped %v)", db.memberships, db.bumped)
	}
	if len(db.actions) != 1 || db.actions[0] != "admin.grant" {
		t.Errorf("audited %v, want [admin.grant]", db.actions)
	}
	if len(db.messages) != 1 || !strings.Contains(db.messages[0], "bob@example.com") {
		t.Errorf("audit message %q must carry the address", db.messages[0])
	}
	// A second run changes no rule.
	if _, err := ensureOperator(ctx, db, "bob@example.com"); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(db.rules) != 1 {
		t.Errorf("rules after re-run = %v, want still one", db.rules)
	}
}

func TestEnsureOperatorNormalizes(t *testing.T) {
	db := newGrantDB()
	db.users["carol@example.com"] = grantUser{id: "u-carol", kind: "human"}
	outcome, err := ensureOperator(context.Background(), db, "  CAROL@Example.COM ")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if outcome != grantMembership {
		t.Errorf("outcome = %q, want membership", outcome)
	}
	if !db.memberships["u-carol/g-system/r-admin"] {
		t.Errorf("memberships = %v, want the normalised address to hit carol's row", db.memberships)
	}

	ruleDB := newGrantDB()
	if _, err := ensureOperator(context.Background(), ruleDB, "  DAVE@Example.COM "); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if _, ok := ruleDB.rules["g-system/dave@example.com/allow"]; !ok {
		t.Errorf("rules = %v, want the rule stored normalised", ruleDB.rules)
	}
}

func TestEnsureOperatorRejectsBadAddress(t *testing.T) {
	for _, bad := range []string{"not-an-address", "@example.com", "alice@", "a@b@c.com", ""} {
		db := newGrantDB()
		db.users["alice@example.com"] = grantUser{id: "u-alice", kind: "human"}
		outcome, err := ensureOperator(context.Background(), db, bad)
		if outcome != grantRefused || err == nil {
			t.Errorf("%q: outcome = %q err = %v, want refused with an error", bad, outcome, err)
		}
		if len(db.queries) != 0 || len(db.execs) != 0 || db.wrote() {
			t.Errorf("%q: the database was touched", bad)
		}
	}
}

func TestEnsureOperatorRefusesMissingSeed(t *testing.T) {
	db := newGrantDB()
	db.groups = map[string]string{} // no root group: bootstrap never ran
	db.users["alice@example.com"] = grantUser{id: "u-alice", kind: "human"}
	if _, err := ensureOperator(context.Background(), db, "alice@example.com"); err == nil {
		t.Error("missing root group: want an error, got nil")
	} else if !strings.Contains(err.Error(), "bootstrap") {
		t.Errorf("missing root group: err = %v, want a bootstrap pointer", err)
	}
	if db.wrote() {
		t.Errorf("a missing group must be refused before any write (memberships %v rules %v actions %v)",
			db.memberships, db.rules, db.actions)
	}
}
