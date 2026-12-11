// Package workflow is the shared, plugin-neutral core of ticket workflows.
//
// The omni server, every plugin (mci, future kinds) and garnish clients
// import this package instead of copying transition logic. It is
// deliberately pure: no DB, no HTTP, no clock beyond what the caller passes
// in.
//
// Who may cross a transition is a role list (roles.go): ValidateRoles checks
// one, Admits decides a caller against it, and MayAdmitHuman answers for a
// client that does not know the person's roles.
//
// The server evaluates guards and decides every ticket state move
// (internal/engine/ticket_moves.go) with Eval and Admits over the
// transition rows; this package is the shared vocabulary and evaluator,
// not the enforcement point. A client may use it to predict the server's
// answer (to hide a button, say), never to widen it.
//
// **invariant:** guard evaluation is fail-closed - a malformed guard,
// unknown operator, or missing field denies with a message, never allows.
package workflow

// Guard grammar versions live in the shared predicate package: Version
// ("v2") is what reads and writes use. Guard text is "" (no guard) or
// "v2:<json>". Unknown versions deny.
