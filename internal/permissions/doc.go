// Package permissions is the hand-written RBAC + ABAC authorization engine for
// the generated server. It is deliberately not generated: there is exactly one
// implementation, it is security-critical, and the DSL cannot usefully
// describe it. Which roles exist and what they grant is database
// configuration; this package only resolves a decision from it.
//
// The engine resolves the role-permission rules for a (user, resource type,
// action) — caching them by the user's permission_version — and applies
// precedence: an explicit deny always wins, an unconditional or
// condition-satisfied allow otherwise grants, and anything unmatched is denied.
//
// Pseudo-resources name things that are not tables. handler:<name> gates
// handler invocation (action invoke). schema gates schema-fragment writes
// (action write): a role granted write on schema in group G, or in an
// ancestor of G, may alter G's fragment (group:<id>) and every descendant
// group's. Resolution with a target path — a grant reaches the subtree —
// is what makes one rule cover a group and its children.
//// **invariant:** Authorize is default-deny — it returns true only when an
// applicable allow rule is found and no applicable deny rule is.
// **invariant:** an explicit deny always outranks an allow, regardless of
// group depth or rule order.
package permissions
