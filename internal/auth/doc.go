// Package auth is the hand-written authentication layer for the generated
// server: it issues and verifies JWTs, generates and checks API keys, and
// provides the HTTP middleware that authenticates a request and attaches the
// resolved user to its context.
//
// Humans and plugins authenticate through the same path — a plugin is just a
// user holding an API key. The middleware's database reads (the
// permission-version check, the API-key lookup) are injected, so the package
// itself has no database dependency.
//
// **invariant:** a request reaches an inner handler with a context user only
// after its credential was verified; otherwise the middleware answers 401.
package auth
