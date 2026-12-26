// Package platform reports the facts the operating system, the shell
// launcher (Git Bash) or the service manager hands this process: whether it
// runs under WSL, the systemd notify socket, the systemd StateDirectory=
// hand-off, the platform's per-user directories, the Windows
// application-install folders and Git Bash's EXEPATH (the Git program/install
// directory), the locale for messages (Locale) — plus the inherited environment itself, handed through unread
// to child processes (Environ).
//
// Invariant: this is the only package in omni that reads the process
// environment, and only for facts set by the OS,
// the shell launcher (Git Bash) or the service manager (or
// to pass the inherited environment, unread, to a child process). Those
// facts cannot live in an ini because no ini can know them in advance.
// The mci tree, which builds against omni, reads the environment only
// through this package too.
// Configuration comes from the ini layers, secrets from a secrets file, and
// parent-to-child plumbing (the dev supervisor's repo directory, the
// orphan-watch pipe) from the child's command line — never from here.
//
// The package is public because plugin modules cannot import internal/.
package platform
