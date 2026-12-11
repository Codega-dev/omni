package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// scriptDB is a canned adminAuditDB for the scim-token provisioning
// path: fresh accounts, existing accounts, and rotate.
type scriptDB struct {
	userID, userKind string
	userErr          error
	systemGroupID    string
	roleID           string
	roleMissingFirst bool
	roleCalls        int
	execs            []string
	auditRows        int
}

func (s *scriptDB) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	s.execs = append(s.execs, sql)
	if strings.Contains(sql, "apikeys (user_id") {
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func (s *scriptDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "FROM users"):
		if s.userErr != nil {
			return rowErr(s.userErr)
		}
		return rowOf(s.userID, s.userKind)
	case strings.Contains(sql, "FROM groups"):
		return rowOf(s.systemGroupID)
	case strings.Contains(sql, "FROM grouproles"):
		if s.roleMissingFirst && s.roleCalls == 0 {
			s.roleCalls++
			return rowErr(pgx.ErrNoRows)
		}
		return rowOf(s.roleID)
	default:
		// The admin-audit insert: succeed silently.
		s.auditRows++
		return rowOf("audit-1")
	}
}

func execCount(db *scriptDB, substr string) int {
	n := 0
	for _, q := range db.execs {
		if strings.Contains(q, substr) {
			n++
		}
	}
	return n
}

func TestEnsureSCIMConnectionFresh(t *testing.T) {
	db := &scriptDB{userID: "svc-1", userKind: "plugin", systemGroupID: "sys", roleID: "r1", roleMissingFirst: true}
	raw, err := ensureSCIMConnection(context.Background(), db, "entra", false)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if raw == "" {
		t.Fatal("must return the raw key once")
	}
	if n := execCount(db, "rolepermissions"); n != 1 {
		t.Fatalf("grant strip ran %d times, want 1", n)
	}
	if n := execCount(db, "INTO memberships"); n != 1 {
		t.Fatalf("membership ensure ran %d times, want 1", n)
	}
	if n := execCount(db, "apikeys (user_id"); n != 1 {
		t.Fatalf("key insert ran %d times, want 1", n)
	}
	if n := execCount(db, "DELETE FROM apikeys"); n != 0 {
		t.Fatalf("fresh mint must not delete keys (got %d)", n)
	}
}

func TestEnsureSCIMConnectionRotate(t *testing.T) {
	db := &scriptDB{userID: "svc-1", userKind: "plugin", systemGroupID: "sys", roleID: "r1"}
	if _, err := ensureSCIMConnection(context.Background(), db, "entra", true); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if n := execCount(db, "DELETE FROM apikeys"); n != 1 {
		t.Fatalf("rotate must delete old keys first (got %d)", n)
	}
	if n := execCount(db, "apikeys (user_id"); n != 1 {
		t.Fatalf("rotate must still mint one key (got %d)", n)
	}
}

func TestEnsureSCIMConnectionRefusesHijack(t *testing.T) {
	db := &scriptDB{userID: "u-9", userKind: "human", systemGroupID: "sys", roleID: "r1"}
	if _, err := ensureSCIMConnection(context.Background(), db, "entra", false); err == nil {
		t.Fatal("must refuse an existing non-plugin users row")
	}
	db = &scriptDB{userErr: errors.New("no rows")}
	if _, err := ensureSCIMConnection(context.Background(), db, "entra", false); err == nil {
		t.Fatal("missing system group must fail")
	}
}

func TestSCIMServiceEmailAndNames(t *testing.T) {
	if got := scimServiceEmail("entra"); got != "scim:entra@localhost" {
		t.Fatalf("email = %q", got)
	}
	for _, bad := range []string{"", "has space", "a/b", "x@y", "a.b", "-lead"} {
		if scimConnectionName.MatchString(bad) {
			t.Fatalf("connection %q must be rejected", bad)
		}
	}
	for _, good := range []string{"entra", "okta-2_x", "trailing-", "UPPER", "a"} {
		if !scimConnectionName.MatchString(good) {
			t.Fatalf("connection %q must be accepted", good)
		}
	}
}
