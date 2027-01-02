package plugin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"example.com/omni/internal/pluginproto"
)

func configTestFields() []ConfigField {
	return []ConfigField{
		{Name: "EARS_MODEL_DIR", Label: "Model directory", Type: ConfigString, Required: true, RestartRequired: true},
		{Name: "EARS_CONCURRENCY", Label: "Concurrency", Type: ConfigInt, Default: 1},
		{Name: "LLM_API_KEY", Label: "API key", Type: ConfigSecret},
	}
}

// TestConfigHandlers_DescribeRedacts is the end-to-end secret property:
// what the plugin announces and serves never carries a secret value, only
// the set flag.
func TestConfigHandlers_DescribeRedacts(t *testing.T) {
	p := testPlugin(t, "ears")
	p.DeclareConfig(configTestFields(), map[string]any{
		"EARS_MODEL_DIR": "/models", "LLM_API_KEY": "sk-live",
	}, "", nil)
	p.ensureConfigHandlers()
	if got := p.HandlerCount(); got != 2 {
		t.Fatalf("HandlerCount = %d, want 2 (describe + set)", got)
	}
	describe, _ := configHandlerNames("ears")
	raw, err := p.handleFns[describe](context.Background(), nil)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	var resp pluginproto.ConfigDescribeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode describe: %v", err)
	}
	if len(resp.Fields) != 3 {
		t.Errorf("fields = %d, want 3", len(resp.Fields))
	}
	if resp.Values["LLM_API_KEY"] != "" {
		t.Errorf("secret leaked: %q", resp.Values["LLM_API_KEY"])
	}
	if !resp.SecretsSet["LLM_API_KEY"] {
		t.Error("secretsSet missing LLM_API_KEY")
	}
}

// TestConfigSet_PersistsAndReportsRestart pins the write path: valid sets
// swap in memory, persist to the ini file, and report restart when a
// changed field requires it; invalid sets change nothing.
func TestConfigSet_PersistsAndReportsRestart(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "ears-plugin.ini")
	if err := os.WriteFile(file, []byte("# operator config\nEARS_MODEL_DIR=/old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := testPlugin(t, "ears")
	p.DeclareConfig(configTestFields(), map[string]any{"EARS_MODEL_DIR": "/old"}, file, nil)
	p.ensureConfigHandlers()
	_, set := configHandlerNames("ears")

	raw, err := p.handleFns[set](context.Background(), []byte(`{"values":{"EARS_MODEL_DIR":"/new"}}`))
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	var resp pluginproto.ConfigSetResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode set: %v", err)
	}
	if !resp.RestartRequired {
		t.Error("RestartRequired = false for a restart-required field")
	}
	if got := p.ConfigValues()["EARS_MODEL_DIR"]; got != "/new" {
		t.Errorf("in-memory value = %v, want /new", got)
	}
	content, _ := os.ReadFile(file)
	if string(content) == "" || !contains(string(content), "EARS_MODEL_DIR=/new") {
		t.Errorf("ini file not updated: %q", content)
	}

	// Invalid set: required field blanked via merge — must fail and keep
	// the current value.
	if _, err := p.handleFns[set](context.Background(), []byte(`{"values":{"EARS_MODEL_DIR":""}}`)); err == nil {
		t.Error("blanking a required field passed")
	}
	if got := p.ConfigValues()["EARS_MODEL_DIR"]; got != "/new" {
		t.Errorf("failed set mutated value to %v", got)
	}
}

// TestConfigSet_RefusesSecretsAndKeepsThemOutOfIni: secrets never reach
// the page or the file. A set carrying a secret value fails; a normal set
// persists everything except secret-typed keys (even when the store holds
// one in memory), and pre-existing secret lines already in the file are
// preserved untouched.
func TestConfigSet_RefusesSecretsAndKeepsThemOutOfIni(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "comms-plugin.ini")
	if err := os.WriteFile(file, []byte("COMMS_SMTP_HOST=mail.example.com\nCOMMS_SMTP_PASSWORD=old-leak\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := testPlugin(t, "comms")
	p.DeclareConfig([]ConfigField{
		{Name: "COMMS_SMTP_HOST", Type: ConfigString},
		{Name: "COMMS_SMTP_PASSWORD", Type: ConfigSecret},
	}, map[string]any{"COMMS_SMTP_HOST": "mail.example.com", "COMMS_SMTP_PASSWORD": "sk-live"}, file, nil)
	p.ensureConfigHandlers()
	_, set := configHandlerNames("comms")

	if _, err := p.handleFns[set](context.Background(), []byte(`{"values":{"COMMS_SMTP_PASSWORD":"sk-new"}}`)); err == nil {
		t.Error("set carrying a secret value passed")
	}
	if got := p.ConfigValues()["COMMS_SMTP_PASSWORD"]; got != "sk-live" {
		t.Errorf("refused set mutated secret to %v", got)
	}

	raw, err := p.handleFns[set](context.Background(), []byte(`{"values":{"COMMS_SMTP_HOST":"mail2.example.com"}}`))
	if err != nil {
		t.Fatalf("clean set: %v", err)
	}
	var resp pluginproto.ConfigSetResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode set: %v", err)
	}
	content, _ := os.ReadFile(file)
	if !contains(string(content), "COMMS_SMTP_HOST=mail2.example.com") {
		t.Errorf("ini not updated: %q", content)
	}
	if contains(string(content), "sk-live") || contains(string(content), "sk-new") {
		t.Errorf("secret value written to ini: %q", content)
	}
	if !contains(string(content), "COMMS_SMTP_PASSWORD=old-leak") {
		t.Errorf("pre-existing ini line not preserved: %q", content)
	}
	if !resp.SecretsSet["COMMS_SMTP_PASSWORD"] {
		t.Error("response lost the secret-set flag")
	}
}

// TestUnconfigured_KeepsOnlyConfigHandlers: a broken process claims no
// WORK handlers, but keep its log and the conventional config pair so the plugins
// page can configure it into service (describe reads the schema, set
// validates and persists to the ini file, restart applies). Its schema
// still rides the register frame so the UI can show what is missing.
func TestUnconfigured_KeepsOnlyConfigHandlers(t *testing.T) {
	p := testPlugin(t, "ears")
	p.DeclareConfig(configTestFields(), map[string]any{}, "", nil)
	p.Handle("transcribe", func(ctx context.Context, body []byte) ([]byte, error) {
		return nil, nil
	})
	// The real RunUnconfigured path (cancelled ctx returns promptly):
	// work handlers drop, the config pair survives as the bootstrap path.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.RunUnconfigured(ctx, "EARS_MODEL_DIR is not set"); err != context.Canceled {
		t.Fatalf("RunUnconfigured with cancelled context = %v, want context.Canceled", err)
	}
	if got := p.HandlerCount(); got != 3 {
		t.Fatalf("HandlerCount = %d unconfigured, want 3 (describe, set and the log)", got)
	}
	describe, set := configHandlerNames("ears")
	p.mu.Lock()
	_, hasDescribe := p.handleFns[describe]
	_, hasSet := p.handleFns[set]
	_, hasWork := p.handleFns["transcribe"]
	p.mu.Unlock()
	if !hasDescribe || !hasSet {
		t.Error("unconfigured plugin lost its config handlers (bootstrap path)")
	}
	if hasWork {
		t.Error("unconfigured plugin kept a work handler it would only fail")
	}
	schema, _, _ := p.configAnnouncementLocked()
	if len(schema) == 0 {
		t.Error("unconfigured announcement carries no schema")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
