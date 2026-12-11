package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"example.com/omni/internal/pluginproto"
)

// Config value types a plugin schema field can declare. Aliases over
// internal/pluginproto so plugins — which cannot import internal/* —
// declare schemas against the SDK surface only.
type ConfigField = pluginproto.ConfigField

const (
	ConfigString = pluginproto.ConfigString
	ConfigInt    = pluginproto.ConfigInt
	ConfigFloat  = pluginproto.ConfigFloat
	ConfigBool   = pluginproto.ConfigBool
	ConfigEnum   = pluginproto.ConfigEnum
	ConfigSecret = pluginproto.ConfigSecret
)

// ConfigApplied is what a plugin's config-update callback reports: whether
// the new values need a process restart (the UI then offers Kill, since
// systemd restarts on exit) and a human-readable note for the UI.
type ConfigApplied struct {
	RestartRequired bool
	Message         string
}

// configStore holds a plugin's current config values: seeded from the
// environment at startup, updated through "<name>.config.set", persisted
// to the plugin's ini file when one is configured.
//
// **invariant:** mu guards values; values only holds keys present in the
// declared schema.
type configStore struct {
	mu     sync.Mutex
	values map[string]any
	file   string
	apply  func(ctx context.Context, changed map[string]any) (ConfigApplied, error)
}

// DeclareConfig announces the operator-editable values this plugin owns.
// fields is the schema the plugins page renders as a form; initial is the
// current values (normally read from the environment by the caller, so
// env stays the seed and the plugin stays the authority). When file is
// non-empty, accepted sets are persisted there as key=value lines, so a
// later restart — including the systemd restart after Kill — keeps them.
// Secret-typed values are never persisted (sets carrying one are refused);
// they arrive via the secrets file and the page shows only set/not-set.
//
// onApplied runs after validation, persistence, and the in-memory swap;
// use it for live-apply of fields that don't need a restart. Fields left
// at RestartRequired (the default) report restart through the set
// response instead.
func (p *Plugin) DeclareConfig(fields []ConfigField, initial map[string]any, file string, onApplied func(ctx context.Context, changed map[string]any) (ConfigApplied, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.configFields = append([]ConfigField(nil), fields...)
	cp := make(map[string]any, len(initial))
	for k, v := range initial {
		cp[k] = v
	}
	p.config = &configStore{values: cp, file: file, apply: onApplied}
}

// ConfigValues returns a copy of the plugin's current config values,
// including secrets. Handlers and describe/set plumbing redact before
// anything crosses the wire.
func (p *Plugin) ConfigValues() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.config == nil {
		return nil
	}
	return p.config.snapshot()
}

func (s *configStore) snapshot() map[string]any {
	out := make(map[string]any, len(s.values))
	for k, v := range s.values {
		out[k] = v
	}
	return out
}

// configHandlerNames returns the conventional reverse-RPC handlers a
// configured plugin serves: "<name>.config.describe" and
// "<name>.config.set". Per-plugin prefixes keep exclusive registrations
// from colliding — a global "config.describe" would let the second
// plugin's registration be rejected.
func configHandlerNames(pluginName string) (describe, set string) {
	return pluginName + ".config.describe", pluginName + ".config.set"
}

// ensureConfigHandlers registers the conventional config handlers when
// the plugin declared a schema and the author didn't register their own
// under the same names. Called from Run before the handler connection
// starts, while the caller holds no lock.
//
// Config handlers survive an unconfigured RunUnconfigured: they are
// control-plane, not work — describing the schema and persisting an
// operator set can never fail work the plugin cannot do, and without
// them an unconfigured plugin could never be configured into service
// from the plugins page (the chicken-and-egg: the GUI writes through
// the live plugin, and a silent one takes no writes). Work handlers
// stay dropped — RunUnconfigured nils them before Run — so a broken
// process still claims nothing it would fail, and exclusive work
// handlers can never be squatted: a same-identity restart takes over
// the session, a different identity is still rejected.
func (p *Plugin) ensureConfigHandlers() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.configFields) == 0 || p.Name == "" {
		return
	}
	describe, set := configHandlerNames(p.Name)
	if p.handleFns == nil {
		p.handleFns = map[string]HandleFunc{}
	}
	if _, ok := p.handleFns[describe]; !ok {
		p.handleFns[describe] = p.serveConfigDescribe
	}
	if _, ok := p.handleFns[set]; !ok {
		p.handleFns[set] = p.serveConfigSet
	}
}

// configAnnouncementLocked marshals the schema plus the redacted current
// values for the register frame. The caller holds p.mu.
func (p *Plugin) configAnnouncementLocked() (schema, values, secretsSet []byte) {
	if len(p.configFields) == 0 {
		return nil, nil, nil
	}
	var current map[string]any
	if p.config != nil {
		current = p.config.snapshot()
	}
	if current == nil {
		current = map[string]any{}
	}
	redacted, set := pluginproto.RedactSecrets(p.configFields, current)
	schema, _ = json.Marshal(p.configFields)
	values, _ = json.Marshal(redacted)
	if len(set) > 0 {
		secretsSet, _ = json.Marshal(set)
	}
	return schema, values, secretsSet
}

// serveConfigDescribe answers "<name>.config.describe" with the schema
// plus the redacted current values.
func (p *Plugin) serveConfigDescribe(_ context.Context, _ []byte) ([]byte, error) {
	p.mu.Lock()
	fields := append([]ConfigField(nil), p.configFields...)
	var values map[string]any
	if p.config != nil {
		values = p.config.snapshot()
	}
	p.mu.Unlock()
	if values == nil {
		values = map[string]any{}
	}
	redacted, secretsSet := pluginproto.RedactSecrets(fields, values)
	return json.Marshal(pluginproto.ConfigDescribeResponse{
		Fields:     fields,
		Values:     redacted,
		SecretsSet: secretsSet,
	})
}

// serveConfigSet answers "<name>.config.set": validate, refuse secrets,
// persist NON-SECRETS to the ini file, swap in memory, run the author's
// live-apply hook, and report whether a restart is needed.
//
// Secrets never persist: a set carrying a secret value is refused with the
// Doppler/drop-in pointer, and the ini write carries the merged values
// minus secret-typed keys (secret lines already in the file are preserved
// untouched, so a working install never breaks on save).
func secretProvided(v any) bool {
	if v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return strings.Trim(strings.TrimSpace(s), `"'`) != ""
	}
	return true
}

// refuseSecretsInSet rejects sets that carry a secret value. Absent keys
// mean "keep" and pass; anything provided must go through Doppler (prod)
// or the plugin's .env (dev), never the page.
func refuseSecretsInSet(fields []ConfigField, values map[string]any) error {
	for _, f := range fields {
		if f.Type != ConfigSecret {
			continue
		}
		if v, ok := values[f.Name]; ok && secretProvided(v) {
			return fmt.Errorf("config: %s is a secret — set it in Doppler (provisions to the plugin's secrets file) or the plugin's .env in dev, never the plugins page", f.Name)
		}
	}
	return nil
}

// withoutSecrets returns values minus secret-typed fields: the ini file
// carries configuration only.
func withoutSecrets(fields []ConfigField, values map[string]any) map[string]any {
	secret := map[string]bool{}
	for _, f := range fields {
		if f.Type == ConfigSecret {
			secret[f.Name] = true
		}
	}
	out := make(map[string]any, len(values))
	for k, v := range values {
		if !secret[k] {
			out[k] = v
		}
	}
	return out
}
func (p *Plugin) serveConfigSet(ctx context.Context, body []byte) ([]byte, error) {
	var req pluginproto.ConfigSetRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("config: bad request: %w", err)
	}
	if req.Values == nil {
		req.Values = map[string]any{}
	}

	p.mu.Lock()
	fields := append([]ConfigField(nil), p.configFields...)
	store := p.config
	p.mu.Unlock()
	if store == nil {
		return nil, fmt.Errorf("config: this plugin exposes no configurable values")
	}

	// Validate the merged result, not just the delta: requiredness is a
	// property of the whole config, and an absent secret on a set means
	// "keep", which only the merge knows.
	store.mu.Lock()
	merged := pluginproto.ApplyConfigSet(fields, store.values, req.Values)
	store.mu.Unlock()
	if err := pluginproto.ValidateConfig(fields, merged, true); err != nil {
		return nil, err
	}

	changed := changedKeys(store.snapshot(), merged)
	restart := restartNeeded(fields, changed)

	// Secrets ride the merge (absent means keep) but never touch the page
	// or the file: refuse provided values, persist the rest.
	if err := refuseSecretsInSet(fields, req.Values); err != nil {
		return nil, err
	}

	store.mu.Lock()
	if store.file != "" {
		if err := writeIniFile(store.file, withoutSecrets(fields, merged)); err != nil {
			store.mu.Unlock()
			return nil, fmt.Errorf("config: saving config: %w", err)
		}
	}
	store.values = merged
	apply := store.apply
	store.mu.Unlock()

	msg := ""
	if apply != nil && len(changed) > 0 {
		applied, err := apply(ctx, changed)
		if err != nil {
			return nil, err
		}
		if !applied.RestartRequired {
			restart = false
			for _, f := range fields {
				if _, ok := changed[f.Name]; ok && f.RestartRequired {
					restart = true
					break
				}
			}
		}
		if applied.RestartRequired {
			restart = true
		}
		msg = applied.Message
	}
	if restart && msg == "" {
		msg = "Restart the plugin (Kill) to apply."
	}
	if !restart && msg == "" {
		msg = "Applied."
	}

	redacted, secretsSet := pluginproto.RedactSecrets(fields, merged)
	return json.Marshal(pluginproto.ConfigSetResponse{
		Values:          redacted,
		SecretsSet:      secretsSet,
		RestartRequired: restart,
		Message:         msg,
	})
}

func changedKeys(before, after map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range after {
		if b, ok := before[k]; !ok || fmt.Sprintf("%v", b) != fmt.Sprintf("%v", v) {
			out[k] = v
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			out[k] = nil
		}
	}
	return out
}

func restartNeeded(fields []ConfigField, changed map[string]any) bool {
	if len(changed) == 0 {
		return false
	}
	for _, f := range fields {
		if _, ok := changed[f.Name]; ok && f.RestartRequired {
			return true
		}
	}
	return false
}

// writeIniFile persists values as key=value lines, preserving comments,
// blank lines, and keys the schema doesn't mention. Values are written
// with String() formatting in sorted key order for appended lines, so
// repeated writes are stable.
func writeIniFile(path string, values map[string]any) error {
	var lines []string
	if f, err := os.Open(path); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			lines = append(lines, sc.Text())
		}
		_ = f.Close()
	}
	seen := map[string]bool{}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		idx := strings.IndexByte(trimmed, '=')
		if idx < 1 {
			continue
		}
		key := strings.TrimSpace(trimmed[:idx])
		v, ok := values[key]
		if !ok {
			continue
		}
		lines[i] = key + "=" + iniFormat(v)
		seen[key] = true
	}
	var missing []string
	for k := range values {
		if !seen[k] {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	for _, k := range missing {
		lines = append(lines, k+"="+iniFormat(values[k]))
	}
	out := strings.Join(lines, "\n")
	if out != "" {
		out += "\n"
	}
	return os.WriteFile(path, []byte(out), 0o600)
}

func iniFormat(v any) string {
	switch n := v.(type) {
	case string:
		return n
	case bool:
		if n {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprintf("%v", v)
	}
}
