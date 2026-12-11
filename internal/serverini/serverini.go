// Package serverini lays out where the omni server's non-secret
// configuration lives: the omni.ini layers every omni process (the
// server, its one-shot subcommands, cmd/migrate, cmd/dev) reads. It
// never consults the environment — configuration is ini-only; secrets
// arrive via env and are read by their callers.
//
// **invariant:** Files and Values read the environment never.
package serverini

import (
	"path/filepath"

	"example.com/omni/inischema"
)

// ProdPath is the RPM-installed file; when it exists it is the only layer.
const ProdPath = "/etc/omni/omni.ini"

// Files resolves omni.ini's layers in the shape every plugin uses
// (inischema.ResolveIniFiles): ProdPath alone when installed; otherwise,
// earliest winning, the working directory's gitignored
// configs/omni.local.ini (a `dev --all` project's own PORT and
// DATABASE_URL, written by `omni project-server init`), the checkout's
// configs/omni.local.ini (one developer's values), the committed sparse
// configs/omni.dev.ini (values that differ from prod for every
// developer), and the shipped configs/omni.ini. repoDir is the omni
// checkout; empty means the working directory.
func Files(repoDir string) inischema.IniFiles {
	if repoDir == "" {
		repoDir = "."
	}
	overlays := []string{filepath.Join("configs", "omni.local.ini")}
	if repo := filepath.Join(repoDir, "configs", "omni.local.ini"); !samePath(repo, overlays[0]) {
		overlays = append(overlays, repo)
	}
	return inischema.ResolveIniFiles(ProdPath, overlays,
		[]string{filepath.Join(repoDir, "configs", "omni.dev.ini")},
		[]string{filepath.Join(repoDir, "configs", "omni.ini")})
}

// Values merges Files(repoDir).Read into one key → value map.
func Values(repoDir string) map[string]string {
	return inischema.ReadConfigMerged(Files(repoDir).Read...)
}

// samePath reports whether a and b name one file once made absolute.
func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	return errA == nil && errB == nil && aa == bb
}
