package engine

import (
	"testing"

	. "example.com/omni/workflow"
)

// Tests for workflow/roles.go live here because workflow/*_test.go is
// outside this plan's surface; they exercise the exported helpers only.

func TestValidateRoles(t *testing.T) {
	tests := []struct {
		name  string
		roles []string
		ok    bool
	}{
		{"nil", nil, true},
		{"empty", []string{}, true},
		{"reserved", []string{"kind:human", "kind:plugin"}, true},
		{"named", []string{"approver", "plugin:mci"}, true},
		{"empty entry", []string{""}, false},
		{"leading space", []string{" approver"}, false},
		{"trailing space", []string{"approver "}, false},
		{"unknown kind", []string{"kind:robot"}, false},
		{"bare kind prefix", []string{"kind:"}, false},
		{"duplicate", []string{"approver", "approver"}, false},
		{"duplicate reserved", []string{"kind:human", "kind:human"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateRoles(tc.roles); (err == nil) != tc.ok {
				t.Fatalf("ValidateRoles(%v) = %v, want ok=%v", tc.roles, err, tc.ok)
			}
		})
	}
}

func TestAdmits(t *testing.T) {
	tests := []struct {
		name   string
		roles  []string
		kind   string
		held   []string
		admits bool
	}{
		{"empty admits human", nil, "human", nil, true},
		{"empty admits plugin", []string{}, "plugin", nil, true},
		{"kind match human", []string{"kind:human"}, "human", nil, true},
		{"kind mismatch", []string{"kind:human"}, "plugin", nil, false},
		{"kind match plugin", []string{"kind:plugin"}, "plugin", nil, true},
		{"held role", []string{"approver"}, "human", []string{"approver"}, true},
		{"role not held", []string{"approver"}, "human", []string{"viewer"}, false},
		{"plugin role held", []string{"plugin:mci"}, "plugin", []string{"plugin:mci"}, true},
		{"any of several", []string{"kind:plugin", "approver"}, "human", []string{"approver"}, true},
		{"none of several", []string{"kind:plugin", "approver"}, "human", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Admits(tc.roles, tc.kind, tc.held); got != tc.admits {
				t.Fatalf("Admits(%v,%q,%v) = %v, want %v", tc.roles, tc.kind, tc.held, got, tc.admits)
			}
		})
	}
}

func TestMayAdmitHuman(t *testing.T) {
	tests := []struct {
		roles []string
		want  bool
	}{
		{nil, true},
		{[]string{}, true},
		{[]string{"kind:human"}, true},
		{[]string{"kind:plugin"}, false},
		{[]string{"approver"}, true},
		{[]string{"kind:plugin", "approver"}, true},
		{[]string{"kind:plugin", "kind:human"}, true},
		{[]string{"plugin:mci"}, false},
		{[]string{"kind:human", "plugin:mci"}, true},
	}
	for _, tc := range tests {
		if got := MayAdmitHuman(tc.roles); got != tc.want {
			t.Errorf("MayAdmitHuman(%v) = %v, want %v", tc.roles, got, tc.want)
		}
	}
}
