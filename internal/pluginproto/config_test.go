package pluginproto

import (
	"testing"
)

func testConfigFields() []ConfigField {
	return []ConfigField{
		{Name: "EARS_MODEL_DIR", Type: ConfigString, Required: true, RestartRequired: true},
		{Name: "EARS_CONCURRENCY", Type: ConfigInt, Default: 1},
		{Name: "WIKI_BACKEND", Type: ConfigEnum, Options: []string{"server", "git"}, Default: "server"},
		{Name: "LLM_API_KEY", Type: ConfigSecret},
		{Name: "VERBOSE", Type: ConfigBool},
	}
}

// TestValidateConfig_RequiredAndTypes pins the contract the plugins page
// relies on: unknown names and type mismatches fail, required fields fail
// when empty, and an absent secret on a set means "keep" rather than an
// error.
func TestValidateConfig_RequiredAndTypes(t *testing.T) {
	fields := testConfigFields()
	ok := map[string]any{
		"EARS_MODEL_DIR":   "/models",
		"EARS_CONCURRENCY": float64(2),
		"WIKI_BACKEND":     "git",
		"VERBOSE":          true,
	}
	if err := ValidateConfig(fields, ok, true); err != nil {
		t.Fatalf("ValidateConfig(ok) = %v", err)
	}
	if err := ValidateConfig(fields, map[string]any{"EARS_CONCURRENCY": 1}, true); err == nil {
		t.Error("missing required EARS_MODEL_DIR passed validation")
	}
	if err := ValidateConfig(fields, map[string]any{
		"EARS_MODEL_DIR": "/m", "WIKI_BACKEND": "svn",
	}, true); err == nil {
		t.Error("bad enum value passed validation")
	}
	if err := ValidateConfig(fields, map[string]any{
		"EARS_MODEL_DIR": "/m", "EARS_CONCURRENCY": "many",
	}, true); err == nil {
		t.Error("string for int field passed validation")
	}
	if err := ValidateConfig(fields, map[string]any{"BOGUS": 1}, true); err == nil {
		t.Error("unknown field passed validation")
	}
}

// TestRedactSecrets_KeepsSetFlag is the secret-hygiene property: values
// crossing to the server/UI never carry a secret, but the set flags say
// which ones hold a value so the form can show "configured".
func TestRedactSecrets_KeepsSetFlag(t *testing.T) {
	fields := testConfigFields()
	values := map[string]any{"EARS_MODEL_DIR": "/m", "LLM_API_KEY": "sk-live"}
	redacted, set := RedactSecrets(fields, values)
	if redacted["LLM_API_KEY"] != "" {
		t.Errorf("secret leaked into redacted values: %q", redacted["LLM_API_KEY"])
	}
	if redacted["EARS_MODEL_DIR"] != "/m" {
		t.Errorf("plain value altered: %q", redacted["EARS_MODEL_DIR"])
	}
	if !set["LLM_API_KEY"] {
		t.Error("secretsSet missing LLM_API_KEY")
	}
	_, set2 := RedactSecrets(fields, map[string]any{"LLM_API_KEY": ""})
	if len(set2) != 0 {
		t.Errorf("empty secret reported as set: %v", set2)
	}
}

// TestApplyConfigSet_KeepsAbsentSecrets pins the merge rule: an absent
// secret keeps the current one, an empty non-required secret clears it.
func TestApplyConfigSet_KeepsAbsentSecrets(t *testing.T) {
	fields := testConfigFields()
	current := map[string]any{"EARS_MODEL_DIR": "/m", "LLM_API_KEY": "sk-live"}
	next := ApplyConfigSet(fields, current, map[string]any{"EARS_CONCURRENCY": 2})
	if next["LLM_API_KEY"] != "sk-live" {
		t.Errorf("absent secret not kept: %v", next["LLM_API_KEY"])
	}
	cleared := ApplyConfigSet(fields, current, map[string]any{"LLM_API_KEY": ""})
	if _, ok := cleared["LLM_API_KEY"]; ok {
		t.Errorf("empty non-required secret not cleared: %v", cleared)
	}
}
