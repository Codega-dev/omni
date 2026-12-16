//go:build !deb

package main

import "context"

// Distro commands provision runs, for the RPM distros (EL10). They sit behind
// the build tag !deb so a Debian port can add provision_deb.go with the same
// names. Nothing is stubbed: `go build -tags deb ./cmd/omni` fails on the
// undefined names until that file exists, and the list is the porting to-do.

// certbotRenewTimer is the systemd timer the certbot package ships for
// certificate renewal (disabled until provision enables it).
const certbotRenewTimer = "certbot-renew.timer"

// installPackage installs pkg (a package name, optionally pinned as
// name-version) from the configured repositories. dnf install is idempotent.
func installPackage(ctx context.Context, pkg string) error {
	return run(ctx, "dnf", "install", "-y", pkg)
}

// installHint is the command an operator types to install pkg by hand, for
// error messages.
func installHint(pkg string) string { return "dnf install " + pkg }
