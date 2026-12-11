package main

import (
	"log"
	"os"
	"os/exec"
	"strings"
)

// Tabbed mode for `omni dev --all --tmux`: one tmux window per project
// instead of one interleaved log stream.
//
// Each window is named for the project (garnish, codega, …) and holds
// two panes: the supervised server on the left, a shell in the project
// directory on the right. tmux owns the processes, so closing this
// terminal (or killing the launcher) never strands them — the session
// persists by design, and `tmux kill-session` is the off switch. That
// persistence is the whole point of tabs over the default multiplexed
// mode, where Ctrl-C stops everything.
//
// Secrets flow naturally: tmux spawns from this process, so every pane
// inherits the caller's environment (doppler secrets included) — no
// secret rides on a command line or in a temp file. Per-project values
// (port, schema dir, supervision) are --dev-* flags built by the same
// helpers as the multiplexed path, so both modes agree on ports and
// databases. There is no orphan pipe here — tmux, not the launcher,
// owns the servers (see devwatch.go for why the default mode needs one).

// defaultTmuxSession is the session `dev --all --tmux` uses unless
// --tmux-session says otherwise.
const defaultTmuxSession = "omni"

// validTmuxSession keeps session names to tmux-safe characters (periods
// and colons address windows/sessions and would misroute targets).
func validTmuxSession(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// tmuxServerCmd builds the server pane's argv: the omni binary with the
// forwarded server flags and the child's --dev-* flags. Separate argv
// elements throughout — no shell, so project names with spaces survive
// intact.
func tmuxServerCmd(bin string, serverArgs []string) []string {
	return append([]string{bin}, serverArgs...)
}

// runDevAllTmux creates (or reuses) the session and one window per
// project, then attaches. Re-running is safe: existing windows are
// left alone, so a second project added to the registry later just
// gains its window.
func runDevAllTmux(entries []projectEntry, flags devFlags, repoDir, schemaDir string) {
	if _, err := exec.LookPath("tmux"); err != nil {
		log.Fatalf("dev --all --tmux: tmux not found — install it (sudo dnf install tmux / sudo apt install tmux) or run without --tmux")
	}
	sess := flags.tmuxSess
	hasSession := tmuxHasSession(sess)
	have := map[string]bool{}
	if hasSession {
		have = tmuxWindowNames(sess)
	}
	for i, e := range entries {
		if have[e.name] {
			log.Printf("dev --all --tmux: window %q exists — skipping (kill it to recreate)", e.name)
			continue
		}
		port := devProjectPort(e.dir, 8080+i)
		dbSource := projectDatabaseSource(e.dir, repoDir)
		argv := tmuxServerCmd(os.Args[0], devServerArgs(flags, e, port, schemaDir, repoDir))
		if !hasSession {
			tmuxRun(append([]string{"new-session", "-d", "-s", sess, "-n", e.name, "-c", e.dir}, argv...)...)
			hasSession = true
		} else {
			tmuxRun(append([]string{"new-window", "-d", "-t", sess, "-n", e.name, "-c", e.dir}, argv...)...)
		}
		// Shell beside the server: same directory, for project commands
		// while the logs scroll.
		tmuxRun("split-window", "-h", "-t", sess+":"+e.name, "-c", e.dir)
		log.Printf("dev --all --tmux: window %s (%s) on port %s db %s", e.name, e.dir, port, dbSource)
	}
	log.Printf("dev --all --tmux: attaching to session %q — prefix+d detaches (servers keep running), `tmux kill-session -t %s` stops everything", sess, sess)
	attach := exec.Command("tmux", "attach-session", "-t", sess)
	attach.Stdin, attach.Stdout, attach.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := attach.Run(); err != nil {
		log.Fatalf("dev --all --tmux: attach: %v", err)
	}
}

// tmuxHasSession reports whether the session exists (a missing tmux
// daemon reads the same as a missing session: create it).
func tmuxHasSession(sess string) bool {
	return exec.Command("tmux", "has-session", "-t", sess).Run() == nil
}

// tmuxWindowNames lists the session's window names. Errors read as
// empty — the caller only consults this when the session exists.
func tmuxWindowNames(sess string) map[string]bool {
	out, err := exec.Command("tmux", "list-windows", "-t", sess, "-F", "#{window_name}").Output()
	if err != nil {
		return map[string]bool{}
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if name := strings.TrimSpace(line); name != "" {
			have[name] = true
		}
	}
	return have
}

// tmuxRun runs one tmux control command, failing loudly with its
// output — a half-built session with no explanation is worse than
// stopping.
func tmuxRun(args ...string) {
	if out, err := exec.Command("tmux", args...).CombinedOutput(); err != nil {
		log.Fatalf("dev --all --tmux: tmux %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
}
