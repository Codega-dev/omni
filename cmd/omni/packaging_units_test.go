package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPackagingUnits keeps the systemd stack honest: every plugin unit and
// omni.service must carry StartLimitIntervalSec=0 (systemd's default five
// starts in ten seconds would strand plugins across a slow server restart),
// a Restart= policy, and a RestartSec=, and every plugins.d roster entry
// must name a unit file that exists.
func TestPackagingUnits(t *testing.T) {
	packagingDir := filepath.Join("..", "..", "packaging")
	if _, err := os.Stat(packagingDir); err != nil {
		t.Skipf("packaging dir absent at %s: %v", packagingDir, err)
	}

	units, err := filepath.Glob(filepath.Join(packagingDir, "*-plugin.service"))
	if err != nil {
		t.Fatalf("glob plugin units: %v", err)
	}
	units = append(units, filepath.Join(packagingDir, "omni.service"))

	if len(units) == 0 {
		t.Skip("no plugin units found")
	}

	for _, unitPath := range units {
		raw, err := os.ReadFile(unitPath)
		if err != nil {
			t.Errorf("read %s: %v", unitPath, err)
			continue
		}
		sections := parseUnitSections(string(raw))
		base := filepath.Base(unitPath)

		unit, ok := sections["Unit"]
		if !ok {
			t.Errorf("%s: missing [Unit] section", base)
			continue
		}
		if got := strings.TrimSpace(unit["StartLimitIntervalSec"]); got != "0" {
			t.Errorf("%s: [Unit] StartLimitIntervalSec = %q, want \"0\"", base, got)
		}

		svc, ok := sections["Service"]
		if !ok {
			t.Errorf("%s: missing [Service] section", base)
			continue
		}
		if got := strings.TrimSpace(svc["Restart"]); got == "" {
			t.Errorf("%s: [Service] missing Restart=", base)
		}
		if got := strings.TrimSpace(svc["RestartSec"]); got == "" {
			t.Errorf("%s: [Service] missing RestartSec=", base)
		}
	}

	entries, err := filepath.Glob(filepath.Join(packagingDir, "plugins.d", "*.json"))
	if err != nil {
		t.Fatalf("glob plugins.d: %v", err)
	}
	for _, entryPath := range entries {
		raw, err := os.ReadFile(entryPath)
		if err != nil {
			t.Errorf("read %s: %v", entryPath, err)
			continue
		}
		var entry struct {
			Unit string `json:"unit"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			t.Errorf("parse %s: %v", filepath.Base(entryPath), err)
			continue
		}
		if entry.Unit == "" {
			t.Errorf("%s: missing unit name", filepath.Base(entryPath))
			continue
		}
		if _, err := os.Stat(filepath.Join(packagingDir, entry.Unit)); err != nil {
			t.Errorf("%s: unit %q has no file in packaging/: %v", filepath.Base(entryPath), entry.Unit, err)
		}
	}
}

// parseUnitSections parses [Unit]/[Service] key=value lines out of a
// systemd unit file. Comments (#/;) and blank lines are ignored.
func parseUnitSections(raw string) map[string]map[string]string {
	sections := map[string]map[string]string{}
	current := ""
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			current = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if _, ok := sections[current]; !ok {
				sections[current] = map[string]string{}
			}
			continue
		}
		if current == "" {
			continue
		}
		key, value, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		sections[current][strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return sections
}
