//go:build !deb

package main

import (
	"context"
	"errors"
	"os"
)

// Distro commands `omni deploy` runs, for the RPM distros (EL10): firewalld
// and dnf-automatic. They sit behind the build tag !deb so a Debian port can
// add deploy_deb.go with the same names. Nothing is stubbed: `go build -tags
// deb ./cmd/omni` fails on the undefined names until that file exists, and
// the list is the porting to-do.

// securityUpdatesConf is the dnf-automatic config deploy writes.
const securityUpdatesConf = "/etc/dnf/automatic.conf"

// automaticConf keeps the box on automatic security updates.
const automaticConf = `[commands]
upgrade_type = security
apply_updates = yes
download_updates = yes
[emitters]
emit_via = stdio
[base]
debuglevel = 1
`

// openWebPorts enables firewalld with http and https allowed and Cockpit closed
// (ssh stays as it is).
func openWebPorts(ctx context.Context, d deployDeps) error {
	cmds := [][]string{
		{"systemctl", "enable", "--now", "firewalld"},
		{"firewall-cmd", "--permanent", "--add-service=http"},
		{"firewall-cmd", "--permanent", "--add-service=https"},
		// Cockpit (a root login page on :9090) is open in EL's default zone.
		{"firewall-cmd", "--permanent", "--remove-service=cockpit"},
		{"firewall-cmd", "--reload"},
	}
	for _, c := range cmds {
		if err := d.run(ctx, c[0], c[1:]...); err != nil {
			return err
		}
	}
	return nil
}

// enableSecurityUpdates turns on automatic updates: security updates of the
// distribution (the dnf-automatic config at d.paths.automatic and its install
// timer), and every new release of omni itself (omni-update.timer, hourly).
// The omni packages need their own timer because dnf-automatic takes only what
// a repository marks as a security fix, which the omni repository never does.
func enableSecurityUpdates(ctx context.Context, d deployDeps) error {
	cur, err := d.readFile(d.paths.automatic)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if string(cur) != automaticConf {
		if err := d.writeFile(d.paths.automatic, []byte(automaticConf), 0o644); err != nil {
			return err
		}
	}
	return d.run(ctx, "systemctl", "enable", "--now", "dnf-automatic-install.timer", "omni-update.timer")
}
