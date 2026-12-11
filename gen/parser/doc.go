// Package parser turns schema DSL source text into a validated ir.Schema.
//
// Parsing runs in three stages: a lexer classifies every line and tokenizes
// the field lines, a recursive parser builds the ir tree, and a validation
// pass checks cross-table references. Parse runs all three. Block kinds are
// `table`, `series`, `file`, and `ticket` — a ticket block is a 1:1 typed
// extension of the Tickets anchor table (the parser injects its
// `id uuid pk ->Tickets.id` column and checks the anchor rules).
//
// **invariant:** Parse returns either a fully-validated ir.Schema and a nil
// error, or the zero ir.Schema and a non-nil error whose message begins with
// the source file path and 1-based line number ("file:line: ...").
package parser
