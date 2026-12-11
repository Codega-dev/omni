package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Compose/roster drift check. ops/docker-compose.yml IS the plugin roster
// for the self-hosting stack: one service per
// packaging/plugins.d/<name>.json drop-in, named after the drop-in, whose
// command is the drop-in's package binary (omni-<x>-plugin), each on its
// own container user (the Dockerfile uid table), all restart:
// unless-stopped. Adding a plugin is adding a service — this test fails
// when a drop-in lands without one, so the two cannot drift apart.
//
// The compose file is read with a small line scanner (two-space-indented
// service names under `services:`, `command:` / `user:` / `restart:`
// lines), not a YAML library: the file keeps a fixed shape on purpose, and
// the check stays dependency-free. Skips when ops/ is absent (e.g. a
// packaging checkout carrying only part of the tree).

// composeService is one parsed compose service: what the drift check holds
// about it (command, user, restart policy).
type composeService struct {
	command string
	user    string
	restart string
}

// composeInfraServices are the compose services that are not plugins: the
// database, the server itself, and the tools profile (postgres-atlas,
// migrator) kept for the atlas parity tests.
var composeInfraServices = map[string]bool{
	"postgres":       true,
	"omni":           true,
	"postgres-atlas": true,
	"migrator":       true,
}

// parseComposeServices scans a docker-compose.yml with no YAML dependency:
// service names are the two-space-indented `name:` lines under `services:`,
// and each service's command/user/restart comes from its own
// more-indented `key: value` lines.
func parseComposeServices(path string) (map[string]composeService, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	services := map[string]composeService{}
	inServices := false
	current := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if len(line) > 0 && line[0] != ' ' && line[0] != '\t' && strings.HasSuffix(strings.TrimSpace(line), ":") {
			inServices = strings.TrimSpace(line) == "services:"
			current = ""
			continue
		}
		if !inServices {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 2 && strings.HasSuffix(trimmed, ":") {
			current = strings.TrimSuffix(trimmed, ":")
			services[current] = composeService{}
			continue
		}
		if current == "" || indent < 4 {
			continue
		}
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		svc := services[current]
		switch strings.TrimSpace(key) {
		case "command":
			svc.command = value
		case "user":
			svc.user = value
		case "restart":
			svc.restart = value
		}
		services[current] = svc
	}
	return services, nil
}

// composeDropIn is the subset of a roster drop-in the drift check reads:
// the service name (file base) must exist and its command must name the
// package binary.
type composeDropIn struct {
	name     string
	package_ string
}

// readComposeDropIns loads every packaging/plugins.d/<name>.json drop-in:
// name from the file base, package binary from the `package` field.
func readComposeDropIns(dir string) ([]composeDropIn, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var dropIns []composeDropIn
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		var body struct {
			Package string `json:"package"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, err
		}
		dropIns = append(dropIns, composeDropIn{
			name:     strings.TrimSuffix(entry.Name(), ".json"),
			package_: body.Package,
		})
	}
	return dropIns, nil
}

func TestComposeMirrorsRoster(t *testing.T) {
	composePath := filepath.Join("..", "..", "ops", "docker-compose.yml")
	if _, err := os.Stat(composePath); err != nil {
		t.Skip("ops/ absent — nothing to drift-check")
	}
	dropIns, err := readComposeDropIns(filepath.Join("..", "..", "packaging", "plugins.d"))
	if err != nil {
		t.Fatalf("read drop-ins: %v", err)
	}
	if len(dropIns) == 0 {
		t.Fatal("no drop-ins found: the roster is empty")
	}
	services, err := parseComposeServices(composePath)
	if err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	// Every drop-in has a service whose command is the package binary.
	for _, dropIn := range dropIns {
		svc, ok := services[dropIn.name]
		if !ok {
			t.Errorf("drop-in %q has no %q service in ops/docker-compose.yml", dropIn.name, dropIn.name)
			continue
		}
		if !strings.Contains(svc.command, dropIn.package_) {
			t.Errorf("service %q command %q does not name the drop-in package binary %q", dropIn.name, svc.command, dropIn.package_)
		}
	}

	// Every plugin service (anything outside the infra set) has a drop-in.
	want := map[string]bool{}
	for _, dropIn := range dropIns {
		want[dropIn.name] = true
	}
	for name := range services {
		if composeInfraServices[name] {
			continue
		}
		if !want[name] {
			t.Errorf("service %q has no packaging/plugins.d/%s.json drop-in", name, name)
		}
	}

	// No two services share a user: the uid is the plugin's identity to
	// the peer-checked bootstrap socket.
	seen := map[string]string{}
	for name, svc := range services {
		if svc.user == "" {
			continue
		}
		if first, dup := seen[svc.user]; dup {
			t.Errorf("services %q and %q share user %q", first, name, svc.user)
			continue
		}
		seen[svc.user] = name
	}

	// The server and every plugin service restart with the host.
	for name, svc := range services {
		if composeInfraServices[name] && name != "omni" {
			continue
		}
		if svc.restart != "unless-stopped" {
			t.Errorf("service %q restart is %q, want unless-stopped", name, svc.restart)
		}
	}
}
