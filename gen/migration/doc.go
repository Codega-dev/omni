// Package migration produces Postgres DDL from a schema DSL and
// applies it to a live database. It serves both halves of the
// codegen migrate pipeline:
//
//   - Generate emits the atlas HCL (atlas/schema.hcl), kept for the
//     transition period during which the parity test compares its
//     output against the native migrator's. Once parity has held for
//     one release, atlas.go and Generate can be removed.
//
//   - BuildDesired + Introspect + Diff + Plan + Apply + Migrate form
//     the native, in-process migrator that cmd/codegen-migrate
//     drives. No external binary, no scratch dev database. The
//     applied DDL runs in a single transaction; failure rolls back
//     atomically.
//
// The native migrator's destructive-op policy is strict by default:
// any drop / type-change / not-null-on-populated requires an
// explicit PlanOptions.AllowDestructive = true (cmd/codegen-migrate
// exposes this as --allow-destructive). The policy exists because
// the production rollout path is `git → CI → RPM`; drift relative
// to the DSL is a bug rather than a feature, and the migrator
// should refuse rather than silently drop a column someone added by
// hand.
//
// **invariant:** Generate's HCL and BuildDesired's Schema describe
// the same set of tables, columns, indexes, foreign keys, and check
// constraints from a given ir.Schema; the parity test asserts that
// applying either against a fresh database yields the same
// introspected Schema.
// **invariant:** Diff(BuildDesired(s), Introspect(conn)) is empty
// whenever conn's schema was last applied by Migrate(s). This is the
// idempotency property cmd/codegen-migrate relies on for safe
// re-apply.
package migration
