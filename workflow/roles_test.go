package workflow

import "testing"

// TestAdmits_ServiceCaller: a service account is never a person and never a
// plugin, so kind:human and kind:plugin edges refuse it; it crosses an edge
// only by holding a role the edge names.
func TestAdmits_ServiceCaller(t *testing.T) {
	held := []string{"mci_executor"}
	if Admits([]string{RoleKindHuman}, "service", held) {
		t.Error("a service caller crossed a kind:human edge")
	}
	if Admits([]string{RoleKindPlugin}, "service", held) {
		t.Error("a service caller crossed a kind:plugin edge")
	}
	if Admits([]string{RoleKindHuman, RoleKindPlugin, "reviewer"}, "service", held) {
		t.Error("a service caller crossed an edge naming only kinds and a role it does not hold")
	}
	if !Admits([]string{RoleKindHuman, "mci_executor"}, "service", held) {
		t.Error("a service caller holding a named role was refused")
	}
}
