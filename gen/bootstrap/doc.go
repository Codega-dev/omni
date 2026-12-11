// Package bootstrap generates the database seed package. The emitted
// generated/bootstrap package creates the records a fresh deployment needs
// before anyone can sign in: a root group, the default admin user, the
// plugin and system_admin roles, the system_admin role's permissions, and
// the admin's membership.
//
// The generator is gated on the standard permission tables (Users, Groups,
// GroupRoles, RolePermissions, Memberships) — like gen/queries' permission
// query, the emitted code assumes that fixed table shape. Only the resource
// list (every table name) is schema-driven.
//
// **invariant:** Generate is deterministic — the same Schema yields
// byte-identical output.
package bootstrap
