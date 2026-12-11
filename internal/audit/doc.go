// Package audit records mutations against @audit tables to the audit_log
// table. It is the hand-written half of Phase A11: the generated resolvers
// (gen/resolvers) run an audited mutation and its audit row inside one
// transaction; this package writes the row.
//
// The audit "middleware" the design sketched is, in practice, the per-resolver
// transaction the generator emits — so this package is only the row writer, a
// raw parameterized INSERT on the transaction it is handed.
//
// **invariant:** Write issues exactly one audit_log INSERT per call, on the
// caller's transaction, so the audit row commits with the mutation or not at
// all.
package audit
