package main

import (
	"testing"

	"example.com/omni/plugin"
)

// TestDeclareValues_MatchIniSchema keeps the three surfaces in sync: the
// ini file, the Config struct (via declareValues), and the served schema.
// A values key with no schema field would fail validation on set; a
// schema field with no values entry would show the schema default instead
// of what the plugin runs with. Either drift fails here, not silently in
// prod.
func TestDeclareValues_MatchIniSchema(t *testing.T) {
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	schema := map[string]plugin.ConfigField{}
	for _, f := range fields {
		if _, dup := schema[f.Name]; dup {
			t.Errorf("duplicate schema field %q", f.Name)
		}
		schema[f.Name] = f
	}
	// The ini-derived schema exposes the file-declared schedules and
	// event rules the hand-written list never carried.
	for _, name := range []string{"RELAY_SCHEDULES", "RELAY_EVENT_RULES"} {
		if _, ok := schema[name]; !ok {
			t.Errorf("schema field %q missing (the ini declares it)", name)
		}
	}
	cfg, reason := loadRelayConfigFrom(map[string]string{}, "")
	if reason != "" {
		t.Fatalf("loadRelayConfigFrom reported %q for defaults", reason)
	}
	vals := declareValues(cfg)
	for key := range vals {
		if _, ok := schema[key]; !ok {
			t.Errorf("values key %q names no schema field (sets would fail validation)", key)
		}
	}
	for name, f := range schema {
		if f.Type == plugin.ConfigSecret {
			continue
		}
		if _, ok := vals[name]; !ok {
			t.Errorf("schema field %q has no values entry (the form would show the default, not the running value)", name)
		}
	}
}
