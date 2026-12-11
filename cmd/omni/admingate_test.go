package main

import (
	"net/http"
	"testing"
)

// testOperatorBearer is the bearer the shared test gate admits. Handler
// unit tests run on fake stores with no database, so they cannot pass a
// real hasSystemAdmin check; they admit this bearer through the allow
// seam instead. Tests pinning the real gate use gateTestPool and a live
// authenticator (see TestAdminGateEmptyToken).
const testOperatorBearer = "Bearer test-operator"

// testOperatorGate is the shared test gate for what the removed operator
// token stood in for: admission to the operator-only handlers. It admits
// exactly testOperatorBearer and refuses everything else, so the wrong-
// token cases keep pinning refusal. Reuse this; do not build a second
// operator fixture.
func testOperatorGate(t *testing.T) *adminGate {
	t.Helper()
	return &adminGate{allow: func(r *http.Request) bool {
		return r.Header.Get("Authorization") == testOperatorBearer
	}}
}

// TestAdminGateNilAdmitsNobody pins the construction rule: with either
// the authenticator or the pool nil (and no test stub), the gate admits
// nobody — there is no token fast path anymore.
func TestAdminGateNilAdmitsNobody(t *testing.T) {
	for _, gate := range []*adminGate{{}, {pool: nil}} {
		r, _ := http.NewRequest(http.MethodPost, "/plugins/kill", nil)
		r.Header.Set("Authorization", testOperatorBearer)
		if gate.allowed(r) {
			t.Errorf("gate %+v admitted a bearer with no authenticator/pool", gate)
		}
	}
}
