//go:build !unix

package gitrepo

import "os/exec"

// Without process groups only git itself is stopped, and at once.

func ownGroup(*exec.Cmd) {}

func stopGroup(cmd *exec.Cmd) error { return cmd.Process.Kill() }

func killGroup(*exec.Cmd) {}
