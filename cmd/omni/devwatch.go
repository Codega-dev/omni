package main

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// Orphan protection for launcher-owned dev servers, in one pipe with no
// new dependencies.
//
// The problem: `omni dev [--all]` children die with the launcher on
// Ctrl-C (exec.CommandContext), but NOT when the launcher's shell dies
// first (closed terminal, killed wrapper) — the servers survive as
// orphans holding their ports, and the next launch fails to bind with
// no visible culprit. Windows has no SIGCHLD-style parent-death signal
// a child can wait on, and a Job Object would need a new dependency.
//
// The mechanism: the launcher creates an os.Pipe per launcher run,
// passes the read end to every server child via ExtraFiles (fd 3,
// named by the --dev-watch-fd flag), and holds the write end for its whole life.
// The server watches the read end; the launcher never writes, so the
// first EOF (or error) means the write end closed — the launcher is
// gone — and the server exits, which in turn reaps its supervised
// plugins through their own CommandContext. Grandchildren never see
// the pipe (no ExtraFiles on their exec), so the chain terminates.
//
// Flag-gated, never default: only a launcher passes --dev-watch-fd. A
// hand-run server (even a supervised one) has no pipe and no watchdog.

// devWatchFDFlag names the inherited pipe fd on the child's command line.
// The value is always "3" (ExtraFiles[0] lands past stdin/stdout/stderr);
// it rides in the flag rather than being hardcoded at both ends so the
// contract is visible. Parent-to-child plumbing is argv, not environment.
const devWatchFDFlag = "--dev-watch-fd="

// devWatchArgs is the flag a launcher appends to a child's argv alongside
// the ExtraFiles pipe.
func devWatchArgs() []string { return []string{devWatchFDFlag + "3"} }

// devWatchFDFrom finds the --dev-watch-fd value in args ("" when absent).
func devWatchFDFrom(args []string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, devWatchFDFlag); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// startDevWatchdog launches the orphan watch when this server was
// started by the dev launcher, and no-ops otherwise. Called once in
// server mode before serving.
func startDevWatchdog(log *slog.Logger) {
	raw := devWatchFDFrom(os.Args[1:])
	if raw == "" {
		return
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 0 {
		return
	}
	f := os.NewFile(uintptr(fd), "dev-watch")
	if f == nil {
		return
	}
	go func() {
		_ = watchFD(f)
		log.Error("dev watchdog: launcher gone — exiting (orphaned servers hold ports)")
		os.Exit(1)
	}()
}

// watchFD blocks until the launcher-owned pipe ends: EOF when the
// launcher's write end closes, or any read error. The launcher never
// writes, so a successful read is treated the same as EOF.
func watchFD(f *os.File) error {
	var buf [1]byte
	_, err := f.Read(buf[:])
	return err
}
