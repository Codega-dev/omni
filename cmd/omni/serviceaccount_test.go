package main

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
)

// serviceDB is a canned adminAuditDB for the service-account path, in the
// style of scriptDB: one users row (absent until inserted, unless seeded),
// groups by path, roles by name, and a memberships set that honours the
// NOT EXISTS guard so a re-run is visible as no new row.
type serviceDB struct {
	userKind    string            // "" = no row yet; the INSERT creates a service row
	groups      map[string]string // path → id
	roles       map[string]string // group id + "/" + name → role id
	memberships map[string]bool   // user/group/role
	keys        []string          // stored key names, in order
	keyHashes   []string
	execs       []string
	actions     []string // audited actions
}

func newServiceDB() *serviceDB {
	return &serviceDB{
		groups:      map[string]string{"root.eng": "g-eng"},
		roles:       map[string]string{"g-eng/mci_executor": "r-exec", "g-eng/search_user": "r-search"},
		memberships: map[string]bool{},
	}
}

func (s *serviceDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	s.execs = append(s.execs, sql)
	switch {
	case strings.Contains(sql, "INSERT INTO users"):
		if s.userKind == "" {
			s.userKind = "service"
		}
	case strings.Contains(sql, "INTO memberships"):
		k := args[0].(string) + "/" + args[1].(string) + "/" + args[2].(string)
		if s.memberships[k] {
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		}
		s.memberships[k] = true
	case strings.Contains(sql, "DELETE FROM apikeys"):
		s.keys, s.keyHashes = nil, nil
	case strings.Contains(sql, "INTO apikeys"):
		s.keyHashes = append(s.keyHashes, args[1].(string))
		s.keys = append(s.keys, args[2].(string))
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (s *serviceDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "FROM users"):
		if s.userKind == "" {
			return rowErr(pgx.ErrNoRows)
		}
		return rowOf("svc-1", s.userKind)
	case strings.Contains(sql, "FROM groups"):
		if id, ok := s.groups[args[0].(string)]; ok {
			return rowOf(id)
		}
		return rowErr(pgx.ErrNoRows)
	case strings.Contains(sql, "FROM grouproles"):
		if id, ok := s.roles[args[0].(string)+"/"+args[1].(string)]; ok {
			return rowOf(id)
		}
		return rowErr(pgx.ErrNoRows)
	default:
		// The admin-audit insert: the action is the fourth argument.
		if len(args) > 3 {
			if a, ok := args[3].(string); ok {
				s.actions = append(s.actions, a)
			}
		}
		return rowOf("audit-1")
	}
}

// wrote reports whether any exec touched memberships or apikeys.
func (s *serviceDB) wrote() bool {
	for _, q := range s.execs {
		if strings.Contains(q, "memberships") || strings.Contains(q, "apikeys") {
			return true
		}
	}
	return false
}

// neverGrants fails when any exec created a role or a grant.
func (s *serviceDB) neverGrants(t *testing.T) {
	t.Helper()
	for _, q := range s.execs {
		if strings.Contains(q, "grouproles") || strings.Contains(q, "rolepermissions") {
			t.Errorf("service-account wrote a role or a grant: %s", q)
		}
	}
}

var bothRoles = []string{"mci_executor", "search_user"}

func TestEnsureServiceAccountFresh(t *testing.T) {
	db := newServiceDB()
	raw, err := ensureServiceAccount(context.Background(), db, "mci-executor@localhost", "root.eng", bothRoles, false)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if raw == "" {
		t.Fatal("must return the raw key once")
	}
	if db.userKind != "service" {
		t.Errorf("user kind = %q, want service", db.userKind)
	}
	inserts := 0
	for _, q := range db.execs {
		if strings.Contains(q, "INSERT INTO users") && strings.Contains(q, "'service'") {
			inserts++
		}
	}
	if inserts != 1 {
		t.Errorf("user insert with kind service ran %d times, want 1", inserts)
	}
	if len(db.memberships) != 2 || !db.memberships["svc-1/g-eng/r-exec"] || !db.memberships["svc-1/g-eng/r-search"] {
		t.Errorf("memberships = %v, want one per role", db.memberships)
	}
	if len(db.keys) != 1 || db.keys[0] != "service:mci-executor@localhost" {
		t.Errorf("keys = %v, want one named service:mci-executor@localhost", db.keys)
	}
	if db.keyHashes[0] != auth.HashAPIKey(raw) || db.keyHashes[0] == raw {
		t.Error("the stored value must be the key's hash, never the key")
	}
	if len(db.actions) != 1 || db.actions[0] != "service-account.issue" {
		t.Errorf("audited %v, want [service-account.issue]", db.actions)
	}
	db.neverGrants(t)
}

func TestEnsureServiceAccountRerun(t *testing.T) {
	db := newServiceDB()
	ctx := context.Background()
	first, err := ensureServiceAccount(ctx, db, "mci-executor@localhost", "root.eng", bothRoles, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ensureServiceAccount(ctx, db, "mci-executor@localhost", "root.eng", bothRoles, false)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(db.memberships) != 2 {
		t.Errorf("memberships after re-run = %d, want still 2", len(db.memberships))
	}
	if len(db.keys) != 2 || first == second {
		t.Errorf("re-run must mint a second, distinct key (keys %v)", db.keys)
	}
	db.neverGrants(t)
}

func TestEnsureServiceAccountRotate(t *testing.T) {
	db := newServiceDB()
	ctx := context.Background()
	if _, err := ensureServiceAccount(ctx, db, "mci-executor@localhost", "root.eng", bothRoles, false); err != nil {
		t.Fatal(err)
	}
	db.execs = nil
	raw, err := ensureServiceAccount(ctx, db, "mci-executor@localhost", "root.eng", bothRoles, true)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	del, ins := -1, -1
	for i, q := range db.execs {
		if strings.Contains(q, "DELETE FROM apikeys") {
			del = i
		}
		if strings.Contains(q, "INTO apikeys") {
			ins = i
		}
	}
	if del < 0 || ins < 0 || del > ins {
		t.Errorf("rotate must delete keys before minting (delete at %d, insert at %d)", del, ins)
	}
	if len(db.keyHashes) != 1 || db.keyHashes[0] != auth.HashAPIKey(raw) {
		t.Errorf("after rotate the only key must be the new one (hashes %v)", db.keyHashes)
	}
}

func TestEnsureServiceAccountRefusesOtherKinds(t *testing.T) {
	for _, kind := range []string{"human", "plugin"} {
		db := newServiceDB()
		db.userKind = kind
		_, err := ensureServiceAccount(context.Background(), db, "someone@example.com", "root.eng", bothRoles, false)
		if err == nil || !strings.Contains(err.Error(), "refusing to hijack") {
			t.Errorf("%s row: err = %v, want the hijack refusal", kind, err)
		}
		if db.wrote() {
			t.Errorf("%s row: a membership or key was written", kind)
		}
	}
}

func TestEnsureServiceAccountRefusesMissingRole(t *testing.T) {
	db := newServiceDB()
	_, err := ensureServiceAccount(context.Background(), db, "mci-executor@localhost", "root.eng", []string{"mci_executor", "no_such_role"}, false)
	if err == nil || !strings.Contains(err.Error(), `"no_such_role"`) || !strings.Contains(err.Error(), "POST /plugins/enable") {
		t.Fatalf("err = %v, want a refusal naming the role and POST /plugins/enable", err)
	}
	if db.wrote() || len(db.memberships) != 0 || len(db.keys) != 0 {
		t.Errorf("a missing role must be refused before any membership or key (execs %v)", db.execs)
	}
	db.neverGrants(t)
}

func TestEnsureServiceAccountRefusesMissingGroup(t *testing.T) {
	db := newServiceDB()
	_, err := ensureServiceAccount(context.Background(), db, "mci-executor@localhost", "root.nope", bothRoles, false)
	if err == nil || !strings.Contains(err.Error(), `"root.nope"`) {
		t.Fatalf("err = %v, want a refusal naming the group", err)
	}
	if db.wrote() {
		t.Errorf("a missing group must be refused before any membership or key (execs %v)", db.execs)
	}
}

func TestRoleFlagsRepeat(t *testing.T) {
	var r roleFlags
	for _, v := range []string{"a", "b"} {
		if err := r.Set(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Set(" "); err == nil {
		t.Error("an empty role must be refused")
	}
	if r.String() != "a,b" {
		t.Errorf("roles = %q, want a,b", r.String())
	}
}
