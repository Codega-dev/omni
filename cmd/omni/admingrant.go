package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// runAdmin handles `omni admin {grant}` — the operator path to name a
// person an operator (a holder of system_admin in the root system group).
// Whoever can run it can already read and write the database, so it adds
// no new trust: it is the install step that names the first operator and
// the way back in when every admin has lost access.
func runAdmin(args []string) {
	if len(args) == 0 {
		log.Fatal("admin: expected a subcommand: grant")
	}
	switch args[0] {
	case "grant":
		adminGrant(args[1:])
	default:
		log.Fatalf("admin: unknown subcommand %q (grant)", args[0])
	}
}

// adminGrant runs `omni admin grant --email <address>` and reports which
// branch ran.
func adminGrant(args []string) {
	fs := flag.NewFlagSet("admin grant", flag.ExitOnError)
	email := fs.String("email", "", "the operator's email address")
	_ = fs.Parse(args)

	if *email == "" {
		log.Fatal("admin grant: --email is required")
	}

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("admin grant: database pool: %v", err)
	}
	defer pool.Close()

	outcome, err := ensureOperator(ctx, pool, *email)
	if err != nil {
		log.Fatalf("admin grant: %v", err)
	}
	switch outcome {
	case grantMembership:
		fmt.Printf("admin: %s is an operator (system_admin in system)\n", normalizeEmail(*email))
	case grantSignupRule:
		fmt.Printf("admin: no account for %s yet; ensured a signup rule so the first verified sign-in creates it as an operator\n", normalizeEmail(*email))
	}
}

// grantOutcome names which branch ensureOperator took.
type grantOutcome string

const (
	// grantRefused is an existing non-human user: nothing is written.
	grantRefused grantOutcome = "refused"
	// grantMembership is an existing human user ensured as a system admin.
	grantMembership grantOutcome = "membership"
	// grantSignupRule is an unknown address: an exact-address allow rule
	// for system/system_admin is ensured.
	grantSignupRule grantOutcome = "rule"
)

// rootAdminRole is the role in the root group (rootGroupPath in
// writescope.go) that makes an operator.
const rootAdminRole = "system_admin"

// ensureOperator names one person an operator, whether or not they have
// signed in yet. The address is normalised the same way sign-in normalises
// it. An existing human user gains a membership in the root system group
// with the system_admin role (no duplicate when it is already there; the
// user's cached permissions go stale exactly like any other membership
// change) and an admin.grant event naming the user is written. An existing
// non-human user is refused with nothing written. An unknown address gains
// an exact-address allow rule for system/system_admin, so the first
// verified sign-in from that address creates the account as an admin, and
// the same audit event is written with the address in the message.
// Re-running changes no membership and no rule.
func ensureOperator(ctx context.Context, db adminAuditDB, email string) (grantOutcome, error) {
	address := normalizeEmail(email)
	if !validSignupAddress(address) {
		return grantRefused, fmt.Errorf("admin grant: --email must be one address with text on both sides of @, got %q", email)
	}

	var userID, kind string
	err := db.QueryRow(ctx,
		`SELECT id::text, kind FROM users WHERE email = $1`, address).Scan(&userID, &kind)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// No such user: an exact-address signup rule instead.
	case err != nil:
		return grantRefused, fmt.Errorf("admin grant: look up %q: %w", address, err)
	case kind != "human":
		return grantRefused, fmt.Errorf("admin grant: users row %q has kind %q; only human accounts can be made operators", address, kind)
	default:
		return grantMembershipFor(ctx, db, userID, address)
	}

	// Unknown address: resolve the root group and its admin role before
	// writing anything, then upsert the exact-address allow rule.
	groupID, roleID, err := rootAdminGrant(ctx, db)
	if err != nil {
		return grantRefused, err
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO signuprules (group_id, domain, effect, role_id)
		      VALUES ($1, $2, 'allow', $3)
		 ON CONFLICT (group_id, domain, effect) DO UPDATE SET role_id = EXCLUDED.role_id`,
		groupID, address, roleID); err != nil {
		return grantRefused, fmt.Errorf("admin grant: ensure signup rule: %w", err)
	}
	auditAdmin(ctx, db, nil, adminAuditEvent{
		Action: "admin.grant", ResourceType: "signuprules",
		Message: fmt.Sprintf("ensured exact-address signup rule for %s as system admin", address),
		Source:  "admin",
	})
	return grantSignupRule, nil
}

// grantMembershipFor ensures the existing human user an operator membership.
// A membership that is already there is left alone (with no version bump),
// so a second run changes nothing.
func grantMembershipFor(ctx context.Context, db adminAuditDB, userID, address string) (grantOutcome, error) {
	groupID, roleID, err := rootAdminGrant(ctx, db)
	if err != nil {
		return grantRefused, err
	}
	var one int
	err = db.QueryRow(ctx,
		`SELECT 1 FROM memberships WHERE user_id = $1::uuid AND group_id = $2::uuid AND group_role_id = $3::uuid`,
		userID, groupID, roleID).Scan(&one)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Not a member yet: join below.
	case err != nil:
		return grantRefused, fmt.Errorf("admin grant: check membership: %w", err)
	default:
		auditAdmin(ctx, db, nil, adminAuditEvent{
			Action: "admin.grant", ResourceType: "memberships", ResourceID: userID,
			Message: fmt.Sprintf("operator grant for %s (%s): already system admin", address, userID),
			Source:  "admin", ActorID: userID,
		})
		return grantMembership, nil
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO memberships (user_id, group_id, group_role_id)
		 SELECT $1::uuid, $2::uuid, $3::uuid
		 WHERE NOT EXISTS (SELECT 1 FROM memberships
		                    WHERE user_id = $1::uuid AND group_id = $2::uuid AND group_role_id = $3::uuid)`,
		userID, groupID, roleID); err != nil {
		return grantRefused, fmt.Errorf("admin grant: ensure membership: %w", err)
	}
	// The grant-version trigger bumps this on a live database; the explicit
	// bump keeps every other membership write's promise (and the fake-DB
	// tests honest) that the user's cached permissions go stale.
	if _, err := db.Exec(ctx,
		`UPDATE users SET permission_version = permission_version + 1 WHERE id = $1::uuid`, userID); err != nil {
		return grantRefused, fmt.Errorf("admin grant: stale permissions: %w", err)
	}
	auditAdmin(ctx, db, nil, adminAuditEvent{
		Action: "admin.grant", ResourceType: "memberships", ResourceID: userID,
		Message: fmt.Sprintf("granted system_admin in system to %s (%s)", address, userID),
		Source:  "admin", ActorID: userID,
	})
	return grantMembership, nil
}

// rootAdminGrant resolves the root system group and its system_admin role.
// A missing group or role is refused before anything is written.
func rootAdminGrant(ctx context.Context, db adminAuditDB) (groupID, roleID string, err error) {
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = 'system'::ltree`).Scan(&groupID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", fmt.Errorf("admin grant: no root system group; run bootstrap first")
		}
		return "", "", fmt.Errorf("admin grant: resolve root group: %w", err)
	}
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		groupID, rootAdminRole).Scan(&roleID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", fmt.Errorf("admin grant: no %q role in the root system group; run bootstrap first", rootAdminRole)
		}
		return "", "", fmt.Errorf("admin grant: resolve %q role: %w", rootAdminRole, err)
	}
	return groupID, roleID, nil
}
