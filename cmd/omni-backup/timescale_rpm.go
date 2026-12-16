//go:build !deb

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// The TimescaleDB package and where it puts its files on the RPM distros. A
// Debian port adds timescale_deb.go with placeTimescale.
const (
	timescalePackage = "timescaledb-2-postgresql-18"
	timescaleInRPM   = "usr/lib64/timescaledb-pg18"
	pgLibDir         = "/usr/pgsql-18/lib"
	pgExtensionDir   = "/usr/pgsql-18/share/extension"
)

// placeTimescale makes TimescaleDB version available to PostgreSQL beside the
// installed one, taking the files from that version's package without
// installing it (installing would replace the current version). remove takes
// away exactly the files it added.
func placeTimescale(version string) (remove func(), err error) {
	var added []string
	remove = func() {
		for _, p := range added {
			os.Remove(p)
		}
	}
	files := map[string]string{
		"timescaledb-" + version + ".so":     pgLibDir,
		"timescaledb-tsl-" + version + ".so": pgLibDir,
		"timescaledb--" + version + ".sql":   pgExtensionDir,
	}
	missing := false
	for name, dir := range files {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			missing = true
		}
	}
	if !missing {
		return remove, nil
	}
	tmp, err := os.MkdirTemp("", "omni-timescale-")
	if err != nil {
		return remove, err
	}
	defer os.RemoveAll(tmp)
	pkg := timescalePackage + "-" + version
	if out, err := exec.Command("dnf", "-y", "download", "--destdir", tmp, pkg).CombinedOutput(); err != nil {
		return remove, fmt.Errorf("download %s: %w: %s", pkg, err, out)
	}
	rpms, _ := filepath.Glob(filepath.Join(tmp, "*.rpm"))
	if len(rpms) != 1 {
		return remove, fmt.Errorf("download %s: got %d packages, want 1", pkg, len(rpms))
	}
	archive, err := exec.Command("rpm2cpio", rpms[0]).Output()
	if err != nil {
		return remove, fmt.Errorf("unpack %s: %w", pkg, err)
	}
	unpack := exec.Command("cpio", "-idm", "--quiet", "--no-absolute-filenames")
	unpack.Dir = tmp
	unpack.Stdin = bytes.NewReader(archive)
	if out, err := unpack.CombinedOutput(); err != nil {
		return remove, fmt.Errorf("unpack %s: %w: %s", pkg, err, out)
	}
	for name, dir := range files {
		target := filepath.Join(dir, name)
		if _, err := os.Stat(target); err == nil {
			continue
		}
		added = append(added, target)
		if out, err := exec.Command("install", "-m", "755", filepath.Join(tmp, timescaleInRPM, name), target).CombinedOutput(); err != nil {
			remove()
			return func() {}, fmt.Errorf("place %s: %w: %s", target, err, out)
		}
	}
	return remove, nil
}
