package main

import (
	"strings"
)

// devLaunch is what `omni dev` tells one server child about the stack it
// belongs to. It rides the child's command line (--dev-* flags built by
// args), never the environment: a stale shell variable can no more steer
// a server than it can override the ini. A production server starts with
// none of these flags, so the zero value is production.
type devLaunch struct {
	// Port overrides the ini PORT: `dev --all` assigns 8080, 8081, ...
	// to projects whose own ini pins none.
	Port string
	// SchemaDir pins OMNI_SCHEMA_DIR absolute: each project server runs
	// in its own directory, where the ini's relative "schema" misses.
	SchemaDir string
	// RepoDir is the omni checkout plugin sources build from, and the
	// home of the shipped configs/omni.ini and its dev layers.
	RepoDir string
	// Project names the stack in supervised plugins' log prefixes.
	Project string
	// Supervise makes this server own its plugins (pluginsupervisor.go).
	Supervise bool
	// Plugins start even without a roster row (`omni dev <name>`).
	Plugins []string
}

// launch is this process's devLaunch, parsed once from os.Args in main
// before any config is read.
var launch devLaunch

const (
	devFlagPort      = "--dev-port="
	devFlagSchemaDir = "--dev-schema-dir="
	devFlagRepoDir   = "--dev-repo-dir="
	devFlagProject   = "--dev-project="
	devFlagPlugins   = "--dev-plugins="
	devFlagSupervise = "--dev-supervise"
)

// parseDevLaunch reads the --dev-* flags out of a server's arguments.
// Anything else is left for the server's own parsing (--allow-destructive)
// or ignored, as server mode always has.
func parseDevLaunch(args []string) devLaunch {
	var l devLaunch
	for _, a := range args {
		switch {
		case a == devFlagSupervise:
			l.Supervise = true
		case strings.HasPrefix(a, devFlagPort):
			l.Port = strings.TrimPrefix(a, devFlagPort)
		case strings.HasPrefix(a, devFlagSchemaDir):
			l.SchemaDir = strings.TrimPrefix(a, devFlagSchemaDir)
		case strings.HasPrefix(a, devFlagRepoDir):
			l.RepoDir = strings.TrimPrefix(a, devFlagRepoDir)
		case strings.HasPrefix(a, devFlagProject):
			l.Project = strings.TrimPrefix(a, devFlagProject)
		case strings.HasPrefix(a, devFlagPlugins):
			for _, name := range strings.Split(strings.TrimPrefix(a, devFlagPlugins), ",") {
				if name = strings.TrimSpace(name); name != "" {
					l.Plugins = append(l.Plugins, name)
				}
			}
		}
	}
	return l
}

// args renders l as the flags parseDevLaunch reads back. Empty fields are
// omitted, so a child only carries what its launcher actually decided.
func (l devLaunch) args() []string {
	var out []string
	if l.Supervise {
		out = append(out, devFlagSupervise)
	}
	if l.Port != "" {
		out = append(out, devFlagPort+l.Port)
	}
	if l.SchemaDir != "" {
		out = append(out, devFlagSchemaDir+l.SchemaDir)
	}
	if l.RepoDir != "" {
		out = append(out, devFlagRepoDir+l.RepoDir)
	}
	if l.Project != "" {
		out = append(out, devFlagProject+l.Project)
	}
	if len(l.Plugins) > 0 {
		out = append(out, devFlagPlugins+strings.Join(l.Plugins, ","))
	}
	return out
}
