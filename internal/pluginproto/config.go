package pluginproto

import (
	"fmt"
	"strings"
)

// Config value types a plugin schema field can declare. The vocabulary
// mirrors the subset of glimmer catalog field types the garnish plugins
// page can render as a form — strings, numbers, bools, enums, and
// secrets (a string the server caches only as "set", never the value).
const (
	ConfigString = "string"
	ConfigInt    = "int"
	ConfigFloat  = "float"
	ConfigBool   = "bool"
	ConfigEnum   = "enum"
	ConfigSecret = "secret"
)

// ConfigField declares one operator-editable value a plugin owns. Name is
// the env/ini key (e.g. "EARS_MODEL_DIR"); the plugin is the authority on
// its names, types, and defaults, and the server caches whatever the
// plugin last announced — on a mismatch the announcement wins, since a
// difference normally means the plugin was updated. Format is orthogonal
// presentation: "csv" renders a string as an inline item list (comma-split
// on read, comma-joined on save) while the wire value stays a plain
// string, so old readers ignore it and validation is unchanged.
//
// **invariant:** Name is non-empty and unique within a schema; Type is one
// of the Config* constants; Options is populated if and only if Type is
// ConfigEnum; Format is empty or a known format ("csv").
type ConfigField struct {
	Name            string   `json:"name"`
	Label           string   `json:"label,omitempty"`
	Type            string   `json:"type"`
	Default         any      `json:"default,omitempty"`
	Doc             string   `json:"doc,omitempty"`
	Options         []string `json:"options,omitempty"`
	Required        bool     `json:"required,omitempty"`
	RestartRequired bool     `json:"restartRequired,omitempty"`
	Format          string   `json:"format,omitempty"`
}

// ConfigDescribeResponse is what a plugin's "<name>.config.describe"
// handler returns: the schema it declares plus its current values with
// secrets redacted (see RedactSecrets). SecretsSet names the secret
// fields that currently hold a value, so the UI can show "configured"
// without ever receiving one.
type ConfigDescribeResponse struct {
	Fields     []ConfigField   `json:"fields"`
	Values     map[string]any  `json:"values"`
	SecretsSet map[string]bool `json:"secretsSet,omitempty"`
}

// ConfigSetRequest is what "<name>.config.set" accepts: the values the
// operator changed. An absent secret means "keep the current one"; an
// empty secret clears it only when the field is not required.
type ConfigSetRequest struct {
	Values map[string]any `json:"values"`
}

// ConfigSetResponse reports what a config.set applied. Values are the
// redacted current values after the write; RestartRequired is true when
// any changed field needs a process restart (the UI then offers the
// existing Kill affordance, since systemd restarts on exit).
type ConfigSetResponse struct {
	Values          map[string]any  `json:"values"`
	SecretsSet      map[string]bool `json:"secretsSet,omitempty"`
	RestartRequired bool            `json:"restartRequired,omitempty"`
	Message         string          `json:"message,omitempty"`
}

// ValidateConfig checks values against fields: unknown names, missing
// required fields, type mismatches, and enum membership. Absent secrets
// on a set mean "keep", so they validate only when present. Numbers
// arriving as JSON float64 are coerced for int/float fields.
func ValidateConfig(fields []ConfigField, values map[string]any, isSet bool) error {
	byName := make(map[string]ConfigField, len(fields))
	for _, f := range fields {
		if f.Name == "" {
			return fmt.Errorf("config: field with empty name")
		}
		if _, dup := byName[f.Name]; dup {
			return fmt.Errorf("config: duplicate field %q", f.Name)
		}
		if f.Format != "" && f.Format != "csv" {
			return fmt.Errorf("config: %q has unknown format %q (want csv)", f.Name, f.Format)
		}
		byName[f.Name] = f
	}
	for name, v := range values {
		f, ok := byName[name]
		if !ok {
			return fmt.Errorf("config: unknown field %q", name)
		}
		if f.Type == ConfigSecret && isSet && v == nil {
			continue
		}
		if err := checkConfigValue(f, v, isSet); err != nil {
			return err
		}
	}
	for _, f := range fields {
		if !f.Required {
			continue
		}
		v, present := values[f.Name]
		if f.Type == ConfigSecret && isSet && !present {
			continue // keep the current secret
		}
		if !present || isEmptyConfigValue(f, v) {
			return fmt.Errorf("config: %q is required", f.Name)
		}
	}
	return nil
}

func checkConfigValue(f ConfigField, v any, isSet bool) error {
	switch f.Type {
	case ConfigString, ConfigSecret:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("config: %q wants a string", f.Name)
		}
		if f.Type == ConfigSecret && isSet && s == "" {
			return nil // keep or clear — requiredness decides
		}
		return nil
	case ConfigBool:
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("config: %q wants a bool", f.Name)
		}
		return nil
	case ConfigInt:
		switch n := v.(type) {
		case int, int8, int16, int32, int64:
			return nil
		case float64:
			if n != float64(int64(n)) {
				return fmt.Errorf("config: %q wants an int", f.Name)
			}
			return nil
		default:
			return fmt.Errorf("config: %q wants an int", f.Name)
		}
	case ConfigFloat:
		switch v.(type) {
		case float32, float64, int, int8, int16, int32, int64:
			return nil
		default:
			return fmt.Errorf("config: %q wants a number", f.Name)
		}
	case ConfigEnum:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("config: %q wants one of %s", f.Name, strings.Join(f.Options, ", "))
		}
		for _, o := range f.Options {
			if s == o {
				return nil
			}
		}
		return fmt.Errorf("config: %q must be one of %s", f.Name, strings.Join(f.Options, ", "))
	default:
		return fmt.Errorf("config: %q has unknown type %q", f.Name, f.Type)
	}
}

func isEmptyConfigValue(f ConfigField, v any) bool {
	switch f.Type {
	case ConfigString, ConfigSecret, ConfigEnum:
		s, _ := v.(string)
		return strings.TrimSpace(s) == ""
	default:
		return v == nil
	}
}

// RedactSecrets copies values with every secret field blanked. The second
// return names the secret fields holding a non-empty value, so the UI can
// show "configured" without the value ever leaving the plugin process.
func RedactSecrets(fields []ConfigField, values map[string]any) (map[string]any, map[string]bool) {
	out := make(map[string]any, len(values))
	for k, v := range values {
		out[k] = v
	}
	set := map[string]bool{}
	for _, f := range fields {
		if f.Type != ConfigSecret {
			continue
		}
		if s, _ := out[f.Name].(string); strings.TrimSpace(s) != "" {
			set[f.Name] = true
		}
		out[f.Name] = ""
	}
	if len(set) == 0 {
		return out, nil
	}
	return out, set
}

// ApplyConfigSet merges a validated set request onto current: present
// values replace, absent secrets are kept, and an empty non-required
// secret clears. Callers validate first; this never fails.
func ApplyConfigSet(fields []ConfigField, current, update map[string]any) map[string]any {
	byName := make(map[string]ConfigField, len(fields))
	for _, f := range fields {
		byName[f.Name] = f
	}
	next := make(map[string]any, len(current)+len(update))
	for k, v := range current {
		next[k] = v
	}
	for k, v := range update {
		f := byName[k]
		if f.Type == ConfigSecret {
			s, _ := v.(string)
			if s == "" && !f.Required {
				delete(next, k)
				continue
			}
			if s == "" {
				continue // keep the current secret
			}
		}
		next[k] = v
	}
	return next
}
