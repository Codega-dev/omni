package plugin

import (
	"log"
	"os"
	"runtime"
)

// secretsInstallDir is where the RPM installs every plugin's secrets file.
const secretsInstallDir = "/etc/omni/"

// SecretsPaths returns the lookup order for the secrets file of the plugin
// named name (e.g. "search-plugin"): the installed /etc/omni/<name>.secrets,
// then the dev copy beside the dev ini — anchored at repoAnchor when the dev
// supervisor passed --repo-dir, then the two CWD spellings (repo root and
// `go run .` from inside plugins/<x>).
func SecretsPaths(name, repoAnchor string) []string {
	file := name + ".secrets"
	paths := []string{secretsInstallDir + file}
	paths = append(paths, RepoConfigBase(repoAnchor, file)...)
	return append(paths, "configs/"+file, "../../configs/"+file)
}

// ReadSecrets reads the first existing file in paths into a map without
// touching the process environment: a secret set only in the environment is
// invisible here. It returns an empty (non-nil) map when no file exists.
// A file readable by group or other is read anyway but logged — the secrets
// file is meant to be 0600.
func ReadSecrets(paths ...string) map[string]string {
	for _, p := range paths {
		m, ok := ReadConfigFile(p)
		if !ok {
			continue
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(p); err == nil && fi.Mode().Perm()&0o077 != 0 {
				log.Printf("plugin: secrets file %s is mode %o; want 0600", p, fi.Mode().Perm())
			}
		}
		return m
	}
	return map[string]string{}
}
