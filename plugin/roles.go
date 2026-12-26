package plugin

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"example.com/omni/internal/pluginproto"
)

// RoleTemplate is one named role template a plugin ships: the grants a
// group instantiates when the operator enables the module for it.
// Re-exported from pluginproto so the register frame and the server
// share one definition.
type RoleTemplate = pluginproto.RoleTemplate

// ParseRoles parses roles.txt bytes: one [name] section header per
// template followed by one grant per line ("<action> <resource>", e.g.
// "read invoices", "invoke accounting.list"). Blank lines and "#"
// comments are ignored. Action and resource are lower-cased; a bare
// invoke name ("accounting.list") is normalized to the handler resource
// ("handler:accounting.list") so templates name handlers the way callers
// invoke them. A "[name]" with no grants is refused.
func ParseRoles(raw []byte) ([]RoleTemplate, error) {
	var out []RoleTemplate
	var cur *RoleTemplate
	lineno := 0
	flush := func() error {
		if cur != nil && len(cur.Grants) == 0 {
			return fmt.Errorf("plugin: roles.txt: section [%s] has no grants", cur.Name)
		}
		return nil
	}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		lineno++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") || len(line) < 3 {
				return nil, fmt.Errorf("plugin: roles.txt line %d: want \"[name]\", got %q", lineno, sc.Text())
			}
			if err := flush(); err != nil {
				return nil, err
			}
			name := strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if name == "" {
				return nil, fmt.Errorf("plugin: roles.txt line %d: empty section name", lineno)
			}
			out = append(out, RoleTemplate{Name: name})
			cur = &out[len(out)-1]
			continue
		}
		if cur == nil {
			return nil, fmt.Errorf("plugin: roles.txt line %d: grant before any [section]", lineno)
		}
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("plugin: roles.txt line %d: want \"<action> <resource>\", got %q", lineno, sc.Text())
		}
		g := Grant{Action: strings.ToLower(fields[0]), Resource: strings.ToLower(fields[1])}
		if g.Action == "invoke" && !strings.HasPrefix(g.Resource, "handler:") {
			g.Resource = "handler:" + g.Resource
		}
		cur.Grants = append(cur.Grants, g)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, nil
	}
	return out, nil
}

// LoadRoles reads a roles.txt manifest. A missing file is not an error —
// it means the plugin ships no role templates.
func LoadRoles(path string) ([]RoleTemplate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return ParseRoles(raw)
}

// RolesFromDir reads dir/roles.txt, falling back to the binary's
// directory and the current working directory when dir is empty.
// Absent files yield no templates, never an error: a plugin whose package
// installs the program alone uses AnnounceManifest.
func RolesFromDir(dir string) ([]RoleTemplate, error) {
	candidates := []string{}
	if dir != "" {
		candidates = append(candidates, filepath.Join(dir, "roles.txt"))
	} else {
		if exe, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Join(filepath.Dir(exe), "roles.txt"))
		}
		candidates = append(candidates, "roles.txt")
	}
	for _, p := range candidates {
		roles, err := LoadRoles(p)
		if err != nil {
			return nil, err
		}
		if roles != nil {
			return roles, nil
		}
		if _, serr := os.Stat(p); serr == nil {
			return nil, nil
		}
	}
	return nil, nil
}

// SetRoles sets the role templates announced at registration; empty announces
// none. A plugin that ships a roles.txt calls AnnounceManifest instead.
func (p *Plugin) SetRoles(roles []RoleTemplate) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Roles = append([]RoleTemplate(nil), roles...)
}
