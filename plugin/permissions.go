package plugin

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"example.com/omni/internal/pluginproto"
)

// Grant is one declared permission: an action on a resource.
// Re-exported from pluginproto so plugin authors import only this package.
type Grant = pluginproto.Grant

// LoadPermissions reads a permissions.txt manifest: one grant per line,
// "<action> <resource>" (for example "read tickets",
// "invoke handler:accounting.close_period"). Blank lines and "#" comments are
// ignored; both fields are lower-cased. A missing file is not an error —
// it means the plugin declares nothing.
func LoadPermissions(path string) ([]Grant, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return ParsePermissions(raw)
}

// ParsePermissions parses manifest bytes in permissions.txt syntax.
func ParsePermissions(raw []byte) ([]Grant, error) {
	var out []Grant
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("plugin: permissions.txt line %d: want \"<action> <resource>\", got %q", lineNo, sc.Text())
		}
		g := Grant{
			Action:   strings.ToLower(fields[0]),
			Resource: strings.ToLower(fields[1]),
		}
		// invoke names a handler resource, and only that: the engine
		// authorizes (caller, handler:<name>, invoke), so a bare name
		// would parse, be granted, and never match. Refused here so the
		// mistake fails at load, not as a 403 at the first call.
		if g.Action == "invoke" && !strings.HasPrefix(g.Resource, "handler:") {
			return nil, fmt.Errorf("plugin: permissions.txt line %d: invoke needs a handler resource — write \"invoke handler:%s\"", lineNo, g.Resource)
		}
		out = append(out, g)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, nil
	}
	return out, nil
}

// PermissionsFromDir reads dir/permissions.txt, falling back to the
// binary's directory and the current working directory when dir is empty.
// Absent files yield an empty manifest, never an error: a plugin whose package
// installs the program alone uses AnnounceManifest.
func PermissionsFromDir(dir string) ([]Grant, error) {
	candidates := []string{}
	if dir != "" {
		candidates = append(candidates, filepath.Join(dir, "permissions.txt"))
	} else {
		if exe, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Join(filepath.Dir(exe), "permissions.txt"))
		}
		candidates = append(candidates, "permissions.txt")
	}
	for _, p := range candidates {
		grants, err := LoadPermissions(p)
		if err != nil {
			return nil, err
		}
		if grants != nil {
			return grants, nil
		}
		// Distinguish "absent" (try next) from "present but empty":
		// LoadPermissions returns nil, nil for absent. Check existence.
		if _, serr := os.Stat(p); serr == nil {
			return nil, nil
		}
	}
	return nil, nil
}
