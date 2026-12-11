package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// runSignupRule handles `server signup-rule {add|list|rm}` — the operator path to
// manage the DB signup policy (the SignupRules table the SSO callback consults).
// It exists so bring-up needs no hand-written SQL; e.g.
//
//	omni signup-rule add --domain '*' --effect allow --group system --role system_admin
//
// opens signups and lands new accounts in the system group as admins.
func runSignupRule(args []string) {
	if len(args) == 0 {
		log.Fatal("signup-rule: expected a subcommand: add | list | rm")
	}
	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("signup-rule: database pool: %v", err)
	}
	defer pool.Close()

	switch args[0] {
	case "add":
		signupRuleAdd(ctx, pool, args[1:])
	case "list":
		signupRuleList(ctx, pool)
	case "rm":
		signupRuleRm(ctx, pool, args[1:])
	default:
		log.Fatalf("signup-rule: unknown subcommand %q (add | list | rm)", args[0])
	}
}

// signupRuleAdd inserts (or updates the role of) one rule. --group accepts a
// group's ltree path or name; omitting it makes the rule global. A group allow
// requires --role (the role new users are granted there). Exactly one of
// --domain (an email domain, or * for any verified email) and --email (one
// exact address, stored normalised) is required.
func signupRuleAdd(ctx context.Context, pool *pgxpool.Pool, args []string) {
	fs := flag.NewFlagSet("signup-rule add", flag.ExitOnError)
	domain := fs.String("domain", "", "email domain, or * for any verified email")
	email := fs.String("email", "", "one exact email address the rule admits (mutually exclusive with --domain)")
	effect := fs.String("effect", "allow", "allow | deny")
	group := fs.String("group", "", "group path (ltree) or name; empty = global (all groups)")
	role := fs.String("role", "", "role name granted in the group on signup (group allow only)")
	_ = fs.Parse(args)

	if (*domain == "") == (*email == "") {
		log.Fatal("signup-rule add: exactly one of --domain or --email is required")
	}
	match := *domain
	if *email != "" {
		match = normalizeEmail(*email)
		if !validSignupAddress(match) {
			log.Fatalf("signup-rule add: --email must be one address with text on both sides of @, got %q", *email)
		}
	} else if strings.Contains(*domain, "@") {
		log.Fatalf("signup-rule add: --domain takes a domain, not an address; use --email %q", *domain)
	}
	if *effect != "allow" && *effect != "deny" {
		log.Fatalf("signup-rule add: --effect must be allow or deny, got %q", *effect)
	}

	var groupID, roleID *string
	if *group != "" {
		var gid string
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM groups WHERE path::text = $1 OR name = $1`, *group).Scan(&gid); err != nil {
			log.Fatalf("signup-rule add: group %q not found: %v", *group, err)
		}
		groupID = &gid
		if *role != "" {
			var rid string
			if err := pool.QueryRow(ctx,
				`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`, gid, *role).Scan(&rid); err != nil {
				log.Fatalf("signup-rule add: role %q not found in group %q: %v", *role, *group, err)
			}
			roleID = &rid
		}
	} else if *role != "" {
		log.Fatal("signup-rule add: --role requires --group (a global rule grants no membership)")
	}
	if *effect == "allow" && groupID != nil && roleID == nil {
		log.Fatal("signup-rule add: a group allow needs --role; omit --group for a global allow (no membership)")
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO signuprules (group_id, domain, effect, role_id)
		      VALUES ($1, $2, $3, $4)
		 ON CONFLICT (group_id, domain, effect) DO UPDATE SET role_id = EXCLUDED.role_id`,
		groupID, match, *effect, roleID); err != nil {
		log.Fatalf("signup-rule add: %v", err)
	}
	fmt.Printf("signup-rule: %s %q for %s\n", *effect, match, groupDesc(*group))
}

func signupRuleList(ctx context.Context, pool *pgxpool.Pool) {
	rows, err := pool.Query(ctx,
		`SELECT s.id::text, COALESCE(g.path::text, '(global)'), s.domain, s.effect, COALESCE(gr.name, '')
		   FROM signuprules s
		   LEFT JOIN groups g ON g.id = s.group_id
		   LEFT JOIN grouproles gr ON gr.id = s.role_id
		  ORDER BY g.path NULLS FIRST, s.domain`)
	if err != nil {
		log.Fatalf("signup-rule list: %v", err)
	}
	defer rows.Close()
	fmt.Printf("%-38s %-22s %-20s %-6s %s\n", "ID", "GROUP", "MATCH", "EFFECT", "ROLE")
	for rows.Next() {
		var id, grp, dom, eff, role string
		if err := rows.Scan(&id, &grp, &dom, &eff, &role); err != nil {
			log.Fatalf("signup-rule list: %v", err)
		}
		fmt.Printf("%-38s %-22s %-20s %-6s %s\n", id, grp, dom, eff, role)
	}
}

func signupRuleRm(ctx context.Context, pool *pgxpool.Pool, args []string) {
	if len(args) != 1 {
		log.Fatal("signup-rule rm: expected exactly one rule id")
	}
	ct, err := pool.Exec(ctx, `DELETE FROM signuprules WHERE id = $1::uuid`, args[0])
	if err != nil {
		log.Fatalf("signup-rule rm: %v", err)
	}
	if ct.RowsAffected() == 0 {
		log.Fatalf("signup-rule rm: no rule with id %s", args[0])
	}
	fmt.Printf("signup-rule: removed %s\n", args[0])
}

// validSignupAddress reports whether addr is one normalised address: exactly
// one "@" with text on both sides.
func validSignupAddress(addr string) bool {
	parts := strings.Split(addr, "@")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

func groupDesc(g string) string {
	if g == "" {
		return "all groups (global)"
	}
	return "group " + g
}
