package main

import (
	"context"
	"flag"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
)

// runGroupMapping handles `omni group-mapping {add|list|rm}` — the operator
// path to manage the SCIM authorization half: which external (IdP-side)
// group feeds which omni group and role. Discovery (the AuthExternalGroups
// rows the IdP pushes) is the auth plugin's; mapping is authorization and
// lives here, in the core GroupMappings table. E.g.
//
//	omni group-mapping add --connection entra --external eng --group acme --role member
//
// maps Entra's "eng" group into the acme group's member role, so every
// pushed member gains that membership with origin "connection:entra".
func runGroupMapping(args []string) {
	if len(args) == 0 {
		log.Fatal("group-mapping: expected a subcommand: add | list | rm")
	}
	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("group-mapping: database pool: %v", err)
	}
	defer pool.Close()

	switch args[0] {
	case "add":
		groupMappingAdd(ctx, pool, args[1:])
	case "list":
		groupMappingList(ctx, pool, args[1:])
	case "rm":
		groupMappingRm(ctx, pool, args[1:])
	default:
		log.Fatalf("group-mapping: unknown subcommand %q (add | list | rm)", args[0])
	}
}

// groupMappingAdd inserts (or renames) one mapping. --group accepts a
// group's ltree path or name; --role names the role granted in that group.
// Re-running with the same four keys only refreshes the display name, so it
// is safe in a container's startup script.
func groupMappingAdd(ctx context.Context, pool *pgxpool.Pool, args []string) {
	fs := flag.NewFlagSet("group-mapping add", flag.ExitOnError)
	connection := fs.String("connection", "", "SCIM connection name (the IdP pushing the group)")
	external := fs.String("external", "", "IdP-side group id (the SCIM resource id the IdP pushes)")
	name := fs.String("name", "", "IdP-side display name (informational, refreshed on re-add)")
	group := fs.String("group", "", "omni group path (ltree) or name the external group maps into")
	role := fs.String("role", "", "role name granted in the group to mapped members")
	_ = fs.Parse(args)

	if *connection == "" {
		log.Fatal("group-mapping add: --connection is required")
	}
	if !scimConnectionName.MatchString(*connection) {
		log.Fatalf("group-mapping add: --connection %q must match %s", *connection, scimConnectionName)
	}
	if *external == "" {
		log.Fatal("group-mapping add: --external is required (the IdP-side group id)")
	}
	if *group == "" {
		log.Fatal("group-mapping add: --group is required")
	}
	if *role == "" {
		log.Fatal("group-mapping add: --role is required")
	}

	var groupID string
	if err := pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path::text = $1 OR name = $1`, *group).Scan(&groupID); err != nil {
		log.Fatalf("group-mapping add: group %q not found: %v", *group, err)
	}
	var roleID string
	if err := pool.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`, groupID, *role).Scan(&roleID); err != nil {
		log.Fatalf("group-mapping add: role %q not found in group %q: %v", *role, *group, err)
	}

	var extName *string
	if *name != "" {
		extName = name
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO groupmappings (connection, external_id, external_name, group_id, group_role_id)
		      VALUES ($1, $2, $3, $4::uuid, $5::uuid)
		 ON CONFLICT (connection, external_id, group_id, group_role_id)
		       DO UPDATE SET external_name = EXCLUDED.external_name`,
		*connection, *external, extName, groupID, roleID); err != nil {
		log.Fatalf("group-mapping add: %v", err)
	}
	fmt.Printf("group-mapping: %s/%s -> %s %s\n", *connection, *external, groupDesc(*group), *role)
}

func groupMappingList(ctx context.Context, pool *pgxpool.Pool, args []string) {
	fs := flag.NewFlagSet("group-mapping list", flag.ExitOnError)
	connection := fs.String("connection", "", "only list mappings for this connection")
	_ = fs.Parse(args)

	q := `SELECT m.id::text, m.connection, m.external_id, COALESCE(m.external_name, ''),
	         COALESCE(g.path::text, '(group gone)'), COALESCE(gr.name, '(role gone)')
	    FROM groupmappings m
	    LEFT JOIN groups g ON g.id = m.group_id
	    LEFT JOIN grouproles gr ON gr.id = m.group_role_id`
	var query string
	var qargs []any
	if *connection != "" {
		query = q + ` WHERE m.connection = $1 ORDER BY m.external_id`
		qargs = []any{*connection}
	} else {
		query = q + ` ORDER BY m.connection, m.external_id`
	}
	rs, err := pool.Query(ctx, query, qargs...)
	if err != nil {
		log.Fatalf("group-mapping list: %v", err)
	}
	defer rs.Close()
	fmt.Printf("%-38s %-16s %-24s %-24s %-22s %s\n", "ID", "CONNECTION", "EXTERNAL", "NAME", "GROUP", "ROLE")
	for rs.Next() {
		var id, conn, ext, nm, grp, role string
		if err := rs.Scan(&id, &conn, &ext, &nm, &grp, &role); err != nil {
			log.Fatalf("group-mapping list: %v", err)
		}
		fmt.Printf("%-38s %-16s %-24s %-24s %-22s %s\n", id, conn, ext, nm, grp, role)
	}
	if err := rs.Err(); err != nil {
		log.Fatalf("group-mapping list: %v", err)
	}
}

func groupMappingRm(ctx context.Context, pool *pgxpool.Pool, args []string) {
	if len(args) != 1 {
		log.Fatal("group-mapping rm: expected exactly one mapping id")
	}
	ct, err := pool.Exec(ctx, `DELETE FROM groupmappings WHERE id = $1::uuid`, args[0])
	if err != nil {
		log.Fatalf("group-mapping rm: %v", err)
	}
	if ct.RowsAffected() == 0 {
		log.Fatalf("group-mapping rm: no mapping with id %s", args[0])
	}
	fmt.Printf("group-mapping: removed %s (managed memberships reconcile on the next sweep)\n", args[0])
}
