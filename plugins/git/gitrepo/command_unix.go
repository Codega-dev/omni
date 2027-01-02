//go:build unix

package gitrepo

import (
	"os/exec"
	"syscall"
)

// ownGroup gives cmd a process group of its own, so that it can be stopped with what it
// started. It has a session of its own as well: git or ssh cannot ask the terminal of a
// server that somebody started by hand then, but fails at once and says why.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func stopGroup(cmd *exec.Cmd) error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }

func killGroup(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
