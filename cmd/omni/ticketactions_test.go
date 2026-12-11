package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/gen/ir"
)

// TestTicketActionResources_AnchorPlusEveryTicketBlock: the grandfather's
// resource set is the Tickets anchor plus every `ticket` block in the
// merged schema — a plugin fragment's kinds included — and never a plain
// table.
func TestTicketActionResources_AnchorPlusEveryTicketBlock(t *testing.T) {
	s := ir.Schema{Tables: map[string]ir.TableDef{
		"Tickets":        {Name: "Tickets"},
		"Invoices":       {Name: "Invoices"},
		"AccessRequests": {Name: "AccessRequests", Ticket: &ir.TicketConfig{}},
		"Bugs":           {Name: "Bugs", Ticket: &ir.TicketConfig{}}, // a plugin fragment's kind
	}}
	got := ticketActionResources(s)
	want := []string{"accessrequests", "bugs", "tickets"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ticketActionResources = %v, want %v", got, want)
	}
	// The anchor is a ticket resource even when the schema has not
	// declared it yet: a state move through updateTickets authorizes there.
	if got := ticketActionResources(ir.Schema{}); !reflect.DeepEqual(got, []string{"tickets"}) {
		t.Errorf("empty schema resources = %v, want [tickets]", got)
	}
}

// grandfatherTx is a fake pgx.Tx: the grant statement returns a canned
// count and role list, the column probe a canned answer; everything is
// recorded. Methods the grandfather never calls stay on the nil embed.
type grandfatherTx struct {
	pgx.Tx
	granted    int64
	roles      []string
	hasVersion bool

	stmts      []string
	args       [][]any
	committed  bool
	rolledBack bool
}

func (f *grandfatherTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.stmts = append(f.stmts, sql)
	f.args = append(f.args, args)
	if strings.Contains(sql, "information_schema.columns") {
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*bool) = f.hasVersion
			return nil
		}}
	}
	return fakeRow{scan: func(dest ...any) error {
		*dest[0].(*int64) = f.granted
		*dest[1].(*[]string) = f.roles
		return nil
	}}
}

func (f *grandfatherTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.stmts = append(f.stmts, sql)
	f.args = append(f.args, args)
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (f *grandfatherTx) Commit(context.Context) error { f.committed = true; return nil }

func (f *grandfatherTx) Rollback(context.Context) error {
	if !f.committed {
		f.rolledBack = true
	}
	return nil
}

type grandfatherDB struct {
	tx     *grandfatherTx
	begins int
}

func (d *grandfatherDB) Begin(context.Context) (pgx.Tx, error) {
	d.begins++
	if d.tx == nil {
		return nil, errors.New("no tx")
	}
	return d.tx, nil
}

func (f *grandfatherTx) has(fragment string) bool {
	for _, s := range f.stmts {
		if strings.Contains(s, fragment) {
			return true
		}
	}
	return false
}

// TestGrandfatherTicketActions_CopiesWriteOnceAndBumpsMembers pins the
// decision: one transaction runs the self-limiting copy over the ticket
// resources and the three actions, then bumps the members of every role
// that gained a grant.
func TestGrandfatherTicketActions_CopiesWriteOnceAndBumpsMembers(t *testing.T) {
	tx := &grandfatherTx{granted: 6, roles: []string{"role-a"}, hasVersion: true}
	db := &grandfatherDB{tx: tx}
	resources := []string{"bugs", "tickets"}
	if err := grandfatherTicketActions(context.Background(), db, resources, quiet()); err != nil {
		t.Fatal(err)
	}
	if db.begins != 1 || !tx.committed {
		t.Fatalf("begins = %d committed = %v, want one committed transaction", db.begins, tx.committed)
	}
	sql := tx.stmts[0]
	for _, want := range []string{
		"INSERT INTO rolepermissions",
		"lower(rp.action) = 'write'",
		// The one-shot guard: no ticket action anywhere yet.
		"NOT EXISTS (SELECT 1 FROM rolepermissions g WHERE lower(g.action) = ANY($2::text[]))",
		"rp.conditions",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("grant statement missing %q:\n%s", want, sql)
		}
	}
	if got := tx.args[0][0]; !reflect.DeepEqual(got, resources) {
		t.Errorf("resources arg = %v, want %v", got, resources)
	}
	if got := tx.args[0][1]; !reflect.DeepEqual(got, []string{"transition", "assign", "change_owner"}) {
		t.Errorf("actions arg = %v, want the three ticket actions", got)
	}
	if !tx.has("UPDATE users SET permission_version") {
		t.Errorf("members of the granted roles were not version-bumped: %v", tx.stmts)
	}
}

// TestGrandfatherTicketActions_NothingGrantedNothingBumped: a later boot
// (guard closed) or a fresh install (no write rows) grants nothing, so
// no session is ended.
func TestGrandfatherTicketActions_NothingGrantedNothingBumped(t *testing.T) {
	tx := &grandfatherTx{hasVersion: true}
	db := &grandfatherDB{tx: tx}
	if err := grandfatherTicketActions(context.Background(), db, []string{"tickets"}, quiet()); err != nil {
		t.Fatal(err)
	}
	if tx.has("UPDATE users") {
		t.Errorf("bumped versions with nothing granted: %v", tx.stmts)
	}
	if !tx.committed {
		t.Error("transaction not committed")
	}
}

// TestGrandfatherTicketActions_NoVersionColumnSkipsBump: a schema that
// predates permission_version still gets its grants.
func TestGrandfatherTicketActions_NoVersionColumnSkipsBump(t *testing.T) {
	tx := &grandfatherTx{granted: 3, roles: []string{"role-a"}}
	db := &grandfatherDB{tx: tx}
	if err := grandfatherTicketActions(context.Background(), db, []string{"tickets"}, quiet()); err != nil {
		t.Fatal(err)
	}
	if tx.has("UPDATE users") {
		t.Errorf("bump issued without the permission_version column: %v", tx.stmts)
	}
	if !tx.committed {
		t.Error("grants not committed")
	}
}
