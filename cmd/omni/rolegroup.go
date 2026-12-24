package main

import (
	"context"
	"fmt"
	"log/slog"
)

// A role is defined in exactly one group (GroupRoles.group_id). Every row
// that names a role must name it in that group: a Memberships row's
// group_role_id belongs to its group_id, a SignupRules row that names
// both a group and a role names a role defined in that group, and a
// GroupMappings row's role belongs to its group_id.
//
// **invariant:** the pairing is enforced by the BEFORE triggers below,
// installed at boot like the grant-version trigger, so no write path
// (GraphQL, the server's own SQL, a CLI, a plugin) can skip it. The
// GraphQL layer (writescope.go) checks the same invariant first and
// refuses with a plain sentence naming the role and both groups; the
// trigger is the backstop that covers every other path and whose error
// still names the role and both groups.
//
// Moving a role (an update of GroupRoles.group_id) is refused while any
// membership, sign-up rule or group mapping names that role, with the
// count of the rows holding it.
//
// Rows that already break the invariant are never rewritten by the
// server: checkRoleGroupInvariant counts them at boot and logs one line
// per table; they keep resolving as they do today until a person fixes
// them.

const roleGroupTriggerSQL = `
CREATE OR REPLACE FUNCTION omni_check_role_group() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
  role_group_id uuid;
  role_name text;
  group_path text;
  role_group_path text;
BEGIN
  IF TG_TABLE_NAME = 'memberships' THEN
    IF NEW.group_id IS NULL OR NEW.group_role_id IS NULL THEN
      RETURN NEW;
    END IF;
  ELSIF TG_TABLE_NAME = 'signuprules' THEN
    IF NEW.group_id IS NULL OR NEW.role_id IS NULL THEN
      RETURN NEW;
    END IF;
  ELSIF TG_TABLE_NAME = 'groupmappings' THEN
    IF NEW.group_id IS NULL OR NEW.group_role_id IS NULL THEN
      RETURN NEW;
    END IF;
  ELSIF TG_TABLE_NAME = 'grouproles' THEN
    -- A role may only move when nothing names it. (Handled below; the
    -- null checks above do not apply to grouproles, which has no
    -- group_role_id column.)
    -- A role may only move when nothing names it.
    IF TG_OP = 'UPDATE' AND NEW.group_id IS DISTINCT FROM OLD.group_id THEN
      DECLARE
        n integer;
      BEGIN
        SELECT (SELECT count(*) FROM memberships WHERE group_role_id = OLD.id)
             + (SELECT count(*) FROM signuprules WHERE role_id = OLD.id)
             + (SELECT count(*) FROM groupmappings WHERE group_role_id = OLD.id)
          INTO n;
        IF n > 0 THEN
          RAISE EXCEPTION 'grouproles: cannot move role % (id %) while % row(s) hold it', OLD.name, OLD.id, n
            USING ERRCODE = '23514';
        END IF;
      END;
    END IF;
    RETURN NEW;
  ELSE
    RETURN NEW;
  END IF;

  IF TG_TABLE_NAME = 'signuprules' THEN
    SELECT group_id INTO role_group_id FROM grouproles WHERE id = NEW.role_id;
  ELSE
    SELECT group_id INTO role_group_id FROM grouproles WHERE id = NEW.group_role_id;
  END IF;
  IF role_group_id IS NULL THEN
    -- The role does not exist: the foreign key reports that.
    RETURN NEW;
  END IF;
  IF role_group_id = NEW.group_id THEN
    RETURN NEW;
  END IF;
  IF TG_TABLE_NAME = 'signuprules' THEN
    SELECT name INTO role_name FROM grouproles WHERE id = NEW.role_id;
  ELSE
    SELECT name INTO role_name FROM grouproles WHERE id = NEW.group_role_id;
  END IF;
  SELECT path::text INTO group_path FROM groups WHERE id = NEW.group_id;
  SELECT path::text INTO role_group_path FROM groups WHERE id = role_group_id;
  RAISE EXCEPTION '%: role "%" is defined in group %, not in %', TG_TABLE_NAME, role_name, COALESCE(role_group_path, role_group_id::text), COALESCE(group_path, NEW.group_id::text)
    USING ERRCODE = '23514';
  RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS omni_role_group ON memberships;
CREATE TRIGGER omni_role_group BEFORE INSERT OR UPDATE ON memberships
  FOR EACH ROW EXECUTE FUNCTION omni_check_role_group();
DROP TRIGGER IF EXISTS omni_role_group ON signuprules;
CREATE TRIGGER omni_role_group BEFORE INSERT OR UPDATE ON signuprules
  FOR EACH ROW EXECUTE FUNCTION omni_check_role_group();
DROP TRIGGER IF EXISTS omni_role_group ON groupmappings;
CREATE TRIGGER omni_role_group BEFORE INSERT OR UPDATE ON groupmappings
  FOR EACH ROW EXECUTE FUNCTION omni_check_role_group();
DROP TRIGGER IF EXISTS omni_role_group ON grouproles;
CREATE TRIGGER omni_role_group BEFORE UPDATE OF group_id ON grouproles
  FOR EACH ROW EXECUTE FUNCTION omni_check_role_group();
`

// ensureRoleGroupTrigger installs the role-group invariant triggers once
// the three tables exist. Before that it does nothing: a trigger on a
// missing table would fail the install, and the schema migration that
// creates the tables has not run yet.
func ensureRoleGroupTrigger(ctx context.Context, db adminAuditDB) error {
	var present bool
	if err := db.QueryRow(ctx, `
		SELECT to_regclass('memberships') IS NOT NULL
		   AND to_regclass('signuprules') IS NOT NULL
		   AND to_regclass('groupmappings') IS NOT NULL
		   AND to_regclass('grouproles') IS NOT NULL`).Scan(&present); err != nil {
		return fmt.Errorf("probe role-group tables: %w", err)
	}
	if !present {
		return nil
	}
	if _, err := db.Exec(ctx, roleGroupTriggerSQL); err != nil {
		return fmt.Errorf("install role-group trigger: %w", err)
	}
	return nil
}

// roleGroupViolations is one table's count of rows breaking the
// invariant, for checkRoleGroupInvariant's log lines.
type roleGroupViolation struct {
	table string
	count int
}

// roleGroupViolationQueries counts, per table, the rows that name a role
// defined in another group. Memberships and GroupMappings always name
// both a group and a role; SignupRules counts only rows naming both
// (a global rule, or a rule with no role, is not a violation).
var roleGroupViolationQueries = []struct {
	table string
	sql   string
}{
	{"memberships", `SELECT count(*) FROM memberships m JOIN grouproles r ON r.id = m.group_role_id WHERE m.group_id IS DISTINCT FROM r.group_id`},
	{"signuprules", `SELECT count(*) FROM signuprules s JOIN grouproles r ON r.id = s.role_id WHERE s.group_id IS NOT NULL AND s.group_id IS DISTINCT FROM r.group_id`},
	{"groupmappings", `SELECT count(*) FROM groupmappings m JOIN grouproles r ON r.id = m.group_role_id WHERE m.group_id IS DISTINCT FROM r.group_id`},
}

// countRoleGroupViolations returns the per-table violation counts for
// the three tables. A table that does not exist yet counts as zero: a
// fresh install has no rows to report.
func countRoleGroupViolations(ctx context.Context, db adminAuditDB) ([]roleGroupViolation, error) {
	out := make([]roleGroupViolation, 0, len(roleGroupViolationQueries))
	for _, q := range roleGroupViolationQueries {
		var n int
		if err := db.QueryRow(ctx, q.sql).Scan(&n); err != nil {
			if isUndefinedTable(err) {
				out = append(out, roleGroupViolation{table: q.table, count: 0})
				continue
			}
			return nil, fmt.Errorf("count %s role-group violations: %w", q.table, err)
		}
		out = append(out, roleGroupViolation{table: q.table, count: n})
	}
	return out, nil
}

// checkRoleGroupInvariant logs one line per table whose rows break the
// role-group invariant, when the count is not zero. It changes nothing:
// pre-existing rows keep resolving as they do today until a person
// fixes them.
func checkRoleGroupInvariant(ctx context.Context, db adminAuditDB, log *slog.Logger) error {
	violations, err := countRoleGroupViolations(ctx, db)
	if err != nil {
		return err
	}
	for _, v := range violations {
		if v.count > 0 {
			log.Warn("rows break the role-group invariant: role defined in another group", "table", v.table, "count", v.count)
		}
	}
	return nil
}

// isUndefinedTable reports whether err is Postgres undefined_table
// (SQLSTATE 42P01), the error a count over a table that does not exist
// yet raises. pgx wraps the PgError, so look through the chain.
func isUndefinedTable(err error) bool {
	for err != nil {
		type sqlStater interface{ SQLState() string }
		if se, ok := err.(sqlStater); ok {
			return se.SQLState() == "42P01"
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
