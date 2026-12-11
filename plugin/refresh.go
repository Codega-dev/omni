package plugin

import "strings"

// isAdminRejection reports whether a server refusal names the
// administrator's verdict (e.g. `plugin "x" was rejected by the
// administrator`). Such a rejection is an operator decision: the SDK must
// never answer it with a re-bootstrap, which could not change the verdict.
func isAdminRejection(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "rejected by the administrator")
}

// isCredentialFailure reports whether a server refusal looks like the
// server no longer recognising our key — the shape a restarted omni
// produces, having forgotten every ephemeral bootstrap key:
//
//   - `registration requires a plugin credential in connection_init`
//   - `auth: unrecognised API key` (HTTP 401 body)
//   - `not authorized to subscribe Tickets` (anonymous after a forgotten key)
//   - `registration requires an authenticated identity`
//
// It deliberately does not match operator problems: an exclusive handler
// owned by another identity, a name bound to a different identity, or a
// pending name all fail closed without a refresh. Callers check
// isAdminRejection first; this is the second gate.
func isCredentialFailure(msg string) bool {
	lowered := strings.ToLower(msg)
	for _, sub := range []string{
		"credential",
		"unrecognised",
		"unrecognized",
		"unauthenticated",
		"authenticated",
		"not authorized",
		"not authorised",
		"unauthorized",
		"unauthorised",
		"missing",
	} {
		if strings.Contains(lowered, sub) {
			return true
		}
	}
	return false
}

// shouldRefreshAfterRejection is the shared gate for refusal-triggered
// refreshes: a credential-looking failure that is not the
// administrator's verdict. Without a Refresh on the client (a configured
// key) the caller's maybeRefresh/tryRefresh still says no, so behaviour
// there is unchanged.
func shouldRefreshAfterRejection(msg string) bool {
	return !isAdminRejection(msg) && isCredentialFailure(msg)
}
