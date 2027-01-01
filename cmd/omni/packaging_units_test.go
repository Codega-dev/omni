package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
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

// unitDirectives returns every value of the ordering and dependency keys in
// a unit file's [Unit] section, split into words (a key may repeat).
func unitDirectives(t *testing.T, path string) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	in := false
	for _, line := range strings.Split(string(raw), "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "[") {
			in = l == "[Unit]"
			continue
		}
		if !in || l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok {
			out[k] = append(out[k], strings.Fields(v)...)
		}
	}
	return out
}

func hasWord(words []string, want string) bool {
	for _, w := range words {
		if w == want {
			return true
		}
	}
	return false
}

// `omni deploy` may run from cloud-init's runcmd, inside cloud-final. A unit
// it starts that waited for cloud-init.target (or cloud-final) would wait on
// the command that started it, forever.
func TestUnitsDoNotWaitOnCloudInit(t *testing.T) {
	packagingDir := filepath.Join("..", "..", "packaging")
	var units []string
	for _, pat := range []string{"*.service", "*.target", "*.path", "*.timer"} {
		m, err := filepath.Glob(filepath.Join(packagingDir, pat))
		if err != nil {
			t.Fatal(err)
		}
		units = append(units, m...)
	}
	if len(units) == 0 {
		t.Skip("no units")
	}
	for _, u := range units {
		d := unitDirectives(t, u)
		for _, key := range []string{"After", "Before", "Requires", "Wants", "BindsTo", "PartOf", "Requisite", "Upholds"} {
			for _, w := range d[key] {
				if strings.HasPrefix(w, "cloud-") {
					t.Errorf("%s: %s=%s would deadlock when started from cloud-init's runcmd", filepath.Base(u), key, w)
				}
			}
		}
	}
}

// No omni service or plugin may start before the cloud metadata guard.
func TestUnitsAreOrderedAfterTheMetadataGuard(t *testing.T) {
	packagingDir := filepath.Join("..", "..", "packaging")
	const guard = "omni-metadata-guard.service"
	guardDir := unitDirectives(t, filepath.Join(packagingDir, guard))
	for _, want := range []string{"omni.service", "omni-provision.service"} {
		if !hasWord(guardDir["Before"], want) {
			t.Errorf("%s is not ordered Before=%s", guard, want)
		}
	}
	for _, name := range []string{"omni.service", "omni-provision.service"} {
		d := unitDirectives(t, filepath.Join(packagingDir, name))
		if !hasWord(d["After"], guard) || !hasWord(d["Requires"], guard) {
			t.Errorf("%s must be After= and Requires= %s", name, guard)
		}
	}
	plugins, _ := filepath.Glob(filepath.Join(packagingDir, "*-plugin.service"))
	if len(plugins) == 0 {
		t.Skip("no plugin units")
	}
	for _, p := range plugins {
		d := unitDirectives(t, p)
		if !hasWord(d["After"], guard) || !hasWord(d["Wants"], guard) {
			t.Errorf("%s must be After= and Wants= %s", filepath.Base(p), guard)
		}
	}
	raw, err := os.ReadFile(filepath.Join(packagingDir, guardNft))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"169.254.169.254", "meta skuid != 0", "reject", "table inet omni_metadata_guard"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s lacks %q", guardNft, want)
		}
	}
	svc, _ := os.ReadFile(filepath.Join(packagingDir, guard))
	if !strings.Contains(string(svc), "[Install]") || !strings.Contains(string(svc), "WantedBy=multi-user.target") {
		t.Errorf("%s must be enable-able so the rule survives a reboot", guard)
	}
}

const guardNft = "omni-metadata-guard.nft"

// The specs pull in everything deploy needs, ship the repositories only in
// omni-release, and keep omni-backup from requiring omni (a cycle).
func TestSpecsRequireWhatDeployNeeds(t *testing.T) {
	packagingDir := filepath.Join("..", "..", "packaging")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(packagingDir, name))
		if err != nil {
			t.Skipf("packaging spec absent: %v", err)
		}
		return string(b)
	}
	omni := read("omni.spec")
	for _, pkg := range []string{"omni-release", "omni-backup", "certbot", "python3-certbot-dns-digitalocean", "doppler", "firewalld", "nftables", "dnf-automatic", "pgvector_18", "postgresql18-server"} {
		if !regexp.MustCompile(`(?m)^Requires:\s+` + regexp.QuoteMeta(pkg) + `\b`).MatchString(omni) {
			t.Errorf("omni.spec does not Require %s", pkg)
		}
	}
	for _, shipped := range []string{"yum.repos.d/omni.repo", "RPM-GPG-KEY-omni"} {
		if strings.Contains(omni, shipped) {
			t.Errorf("omni.spec still ships %s; omni-release owns it", shipped)
		}
	}
	if regexp.MustCompile(`(?m)^Requires:\s+omni(\s|$)`).MatchString(read("omni-backup.spec")) {
		t.Error("omni-backup.spec requires omni, which requires omni-backup")
	}
	rel := read("omni-release.spec")
	if !strings.Contains(rel, "BuildArch:      noarch") || !regexp.MustCompile(`(?m)^Requires:\s+epel-release`).MatchString(rel) {
		t.Error("omni-release must be noarch and require epel-release")
	}
	for _, f := range []string{"omni.repo", "RPM-GPG-KEY-omni", "omni-release/omni-pgdg.repo", "omni-release/omni-timescaledb.repo", "omni-release/omni-doppler.repo",
		"omni-release/RPM-GPG-KEY-omni-pgdg", "omni-release/RPM-GPG-KEY-omni-timescale", "omni-release/RPM-GPG-KEY-omni-doppler"} {
		if _, err := os.Stat(filepath.Join(packagingDir, f)); err != nil {
			t.Errorf("omni-release source %s: %v", f, err)
		}
	}
	// PGDG must outrank AppStream, which also ships postgresql18-*.
	pgdg := read("omni-release/omni-pgdg.repo")
	if len(regexp.MustCompile(`(?m)^priority=1$`).FindAllString(pgdg, -1)) != 2 {
		t.Error("both PGDG sections must carry priority=1")
	}
}

// TestPluginPackagesLetThePluginSaveItsSettings holds every plugin package to
// what the Plugins page needs: a unit that names its ini in ReadWritePaths has
// a package whose %post gives that file to the unit's user. rpm unpacks files
// as root, so without it every save fails with "permission denied".
func TestPluginPackagesLetThePluginSaveItsSettings(t *testing.T) {
	packagingDir := filepath.Join("..", "..", "packaging")
	units, err := filepath.Glob(filepath.Join(packagingDir, "omni-*-plugin.service"))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, unit := range units {
		text, err := os.ReadFile(unit)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(`(?m)^User=(\S+)$`).FindSubmatch(text)
		if m == nil {
			t.Errorf("%s: no User=", filepath.Base(unit))
			continue
		}
		user := string(m[1])
		for _, w := range regexp.MustCompile(`(?m)^ReadWritePaths=(/etc/omni/\S+\.ini)$`).FindAllSubmatch(text, -1) {
			path := string(w[1])
			checked++
			spec := strings.TrimSuffix(unit, ".service") + ".spec"
			raw, err := os.ReadFile(spec)
			if err != nil {
				t.Errorf("%s: %v", filepath.Base(unit), err)
				continue
			}
			_, post, _ := strings.Cut(string(raw), "\n%post\n")
			post, _, _ = strings.Cut(post, "\n%preun\n")
			want := "\nchown " + user + ": %{_sysconfdir}" + strings.TrimPrefix(path, "/etc") + " || :\n"
			if !strings.Contains("\n"+post, want) {
				t.Errorf("%s: %%post does not run %q, so the plugin cannot save its settings", filepath.Base(spec), strings.TrimSpace(want))
			}
		}
	}
	if checked < 9 {
		t.Errorf("checked %d plugin settings files, want the nine plugins' at least", checked)
	}
}
