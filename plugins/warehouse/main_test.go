package main

import (
	"testing"

	"example.com/omni/plugin"
)

func TestRolesTemplates(t *testing.T) {
	roles, err := plugin.LoadRoles("roles.txt")
	if err != nil {
		t.Fatalf("LoadRoles: %v", err)
	}
	if len(roles) != 2 {
		t.Fatalf("len(roles) = %d, want 2", len(roles))
	}
	wantNames := []string{"warehouse_user", "warehouse_admin"}
	wantGrants := [][]struct {
		Action   string
		Resource string
	}{
		{
			{Action: "read", Resource: "metricpoints"},
			{Action: "subscribe", Resource: "metricpoints"},
			{Action: "read", Resource: "warehouseruns"},
		},
		{
			{Action: "read", Resource: "metricpoints"},
			{Action: "subscribe", Resource: "metricpoints"},
			{Action: "read", Resource: "warehouseruns"},
			{Action: "invoke", Resource: "handler:warehouse.*"},
		},
	}
	for i, r := range roles {
		if r.Name != wantNames[i] {
			t.Errorf("roles[%d].Name = %q, want %q", i, r.Name, wantNames[i])
		}
		want := wantGrants[i]
		if len(r.Grants) != len(want) {
			t.Errorf("roles[%s]: %d grants, want %d", r.Name, len(r.Grants), len(want))
			continue
		}
		for j, g := range r.Grants {
			if g.Action != want[j].Action || g.Resource != want[j].Resource {
				t.Errorf("roles[%s].Grants[%d] = {%s %s}, want {%s %s}", r.Name, j, g.Action, g.Resource, want[j].Action, want[j].Resource)
			}
		}
	}
}
