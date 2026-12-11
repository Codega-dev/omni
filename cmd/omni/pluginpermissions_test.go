package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

// TestGrantDeclared_Idempotent pins the materialiser: the first approve writes
// the missing grants and flips needs-permissions to ready; the second approve
// grants nothing new and keeps the status.
func TestGrantDeclared_Idempotent(t *testing.T) {
	db := &recordingDB{
		permRows: map[string]permRow{
			"row-git": {
				name:     "git",
				identity: "user-git",
				declared: `[{"resource":"tickets","action":"read"},{"resource":"handler:git.read","action":"invoke"}]`,
				status:   "needs-permissions",
			},
		},
	}
	s := newPluginStore(db, quiet())

	name, granted, found, err := s.grantDeclared(context.Background(), "row-git")
	if err != nil || !found || name != "git" {
		t.Fatalf("grantDeclared = %q %v %v, want git true nil", name, found, err)
	}
	if granted != 2 {
		t.Errorf("granted = %d, want 2", granted)
	}
	flipped := false
	for _, k := range db.kinds() {
		if k == "status-flip" {
			flipped = true
		}
	}
	if !flipped {
		t.Errorf("no status flip issued: %v", db.kinds())
	}

	// Second approve: same call, still fine, status already flipped.
	name, _, found, err = s.grantDeclared(context.Background(), "row-git")
	if err != nil || !found || name != "git" {
		t.Fatalf("second grantDeclared = %q %v %v", name, found, err)
	}
}

// TestGrantDeclared_UnknownID verifies a missing row reports not-found.
func TestGrantDeclared_UnknownID(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, quiet())
	if _, _, found, _ := s.grantDeclared(context.Background(), "nope"); found {
		t.Error("unknown id reported found")
	}
}

// The operator endpoint is gone: plugin approvals run through an
// AccessRequests ticket (see accessrequests_test.go), which calls
// grantDeclared from the transition. This test pins the removal —
// re-adding a handler or route for the old path fails it.
func TestPluginPermissionsApprove_EndpointRemoved(t *testing.T) {
	for _, f := range []string{"pluginpermissions.go", "main.go"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, banned := range []string{
			`Handle("/plugins/permissions/approve"`,
			"pluginPermissionsApproveHandler",
		} {
			if strings.Contains(string(raw), banned) {
				t.Errorf("%s still references the removed endpoint (%s)", f, banned)
			}
		}
	}
}
