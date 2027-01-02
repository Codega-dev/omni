package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func requireBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	return bash
}

func makeFile(t *testing.T, root, rel string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustExist(t *testing.T, root, rel string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
		t.Errorf("expected %s to exist: %v", rel, err)
	}
}

func mustNotExist(t *testing.T, root, rel string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
		t.Errorf("expected %s to be removed", rel)
	}
}

func runPrune(t *testing.T, bash, version, root string) (string, error) {
	t.Helper()
	cmd := exec.Command(bash, filepath.Join("..", "scripts", "prune-rpmbuild.sh"), version, root)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestPruneRpmbuild(t *testing.T) {
	bash := requireBash(t)
	root := t.TempDir()

	x86 := func(name string) string { return filepath.Join("RPMS", "x86_64", name) }
	noarch := func(name string) string { return filepath.Join("RPMS", "noarch", name) }
	src := func(name string) string { return filepath.Join("SOURCES", name) }

	// Five releases: 0.1.9-400, 0.1.17-99, 0.1.17-520 (given version),
	// 0.1.17-600, 0.1.18-1. The three newest are 0.1.17-520, 0.1.17-600
	// and 0.1.18-1 (numeric release ordering, not lexicographic).
	releases := []string{"0.1.9-400", "0.1.17-99", "0.1.17-520", "0.1.17-600", "0.1.18-1"}
	for _, rel := range releases {
		makeFile(t, root, x86("omni-"+rel+".x86_64.rpm"))
		makeFile(t, root, x86("riki-wiki-"+rel+".x86_64.rpm"))
		makeFile(t, root, x86("mdrag-"+rel+".x86_64.rpm"))
		makeFile(t, root, noarch("omni-release-"+rel+".noarch.rpm"))
	}
	// The .el10.el10 spelling counts as an omni release too.
	makeFile(t, root, x86("omni-0.1.17-520.el10.el10.x86_64.rpm"))
	// Packages outside the list (riki-wiki, mdrag) and other non-list
	// names must survive untouched: a bare omni-* stranger, model files,
	// keys and .repo files.
	makeFile(t, root, x86("omni-something-else-1.0-1.x86_64.rpm"))
	makeFile(t, root, src("model_quantized.onnx"))
	makeFile(t, root, src("tokenizer.json"))
	makeFile(t, root, src("RPM-GPG-KEY-omni"))
	makeFile(t, root, src("omni.repo"))
	makeFile(t, root, src("omni-0.1.17.tar.gz"))
	makeFile(t, root, src("omni-0.1.18.tar.gz"))
	makeFile(t, root, src("omni-0.1.9.tar.gz"))
	// Plugin and omni-backup archives: stale versions of these must go
	// too, even though their names also start with "omni-".
	makeFile(t, root, src("omni-git-plugin-0.1.17.tar.gz"))
	makeFile(t, root, src("omni-git-plugin-0.1.18.tar.gz"))
	makeFile(t, root, src("omni-git-plugin-0.1.9.tar.gz"))
	makeFile(t, root, src("omni-wiki-plugin-0.1.18.tar.gz"))
	makeFile(t, root, src("omni-backup-0.1.17.tar.gz"))
	makeFile(t, root, src("omni-backup-0.1.9.tar.gz"))

	out, err := runPrune(t, bash, "0.1.17", root)
	if err != nil {
		t.Fatalf("prune failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "kept releases:") {
		t.Fatalf("expected one summary line, got %q", out)
	}
	if strings.Count(strings.TrimSpace(out), "\n") != 0 {
		t.Fatalf("expected exactly one line, got %q", out)
	}

	for _, rel := range releases {
		mustExist(t, root, x86("riki-wiki-"+rel+".x86_64.rpm"))
		mustExist(t, root, x86("mdrag-"+rel+".x86_64.rpm"))
	}
	for _, rel := range []string{"0.1.17-520", "0.1.17-600", "0.1.18-1"} {
		mustExist(t, root, x86("omni-"+rel+".x86_64.rpm"))
		mustExist(t, root, noarch("omni-release-"+rel+".noarch.rpm"))
	}
	for _, rel := range []string{"0.1.9-400", "0.1.17-99"} {
		mustNotExist(t, root, x86("omni-"+rel+".x86_64.rpm"))
		mustNotExist(t, root, noarch("omni-release-"+rel+".noarch.rpm"))
	}
	mustExist(t, root, x86("omni-0.1.17-520.el10.el10.x86_64.rpm"))
	mustExist(t, root, x86("omni-something-else-1.0-1.x86_64.rpm"))
	mustExist(t, root, src("model_quantized.onnx"))
	mustExist(t, root, src("tokenizer.json"))
	mustExist(t, root, src("RPM-GPG-KEY-omni"))
	mustExist(t, root, src("omni.repo"))
	mustExist(t, root, src("omni-0.1.17.tar.gz"))
	mustNotExist(t, root, src("omni-0.1.18.tar.gz"))
	mustNotExist(t, root, src("omni-0.1.9.tar.gz"))
	mustExist(t, root, src("omni-git-plugin-0.1.17.tar.gz"))
	mustNotExist(t, root, src("omni-git-plugin-0.1.18.tar.gz"))
	mustNotExist(t, root, src("omni-git-plugin-0.1.9.tar.gz"))
	mustNotExist(t, root, src("omni-wiki-plugin-0.1.18.tar.gz"))
	mustExist(t, root, src("omni-backup-0.1.17.tar.gz"))
	mustNotExist(t, root, src("omni-backup-0.1.9.tar.gz"))

	// Second run: nothing to remove, nothing printed.
	out, err = runPrune(t, bash, "0.1.17", root)
	if err != nil {
		t.Fatalf("second run failed: %v\n%s", err, out)
	}
	if out != "" {
		t.Fatalf("second run should print nothing, got %q", out)
	}
}

func TestPruneRpmbuildMissingVersion(t *testing.T) {
	bash := requireBash(t)
	root := t.TempDir()
	makeFile(t, root, filepath.Join("RPMS", "x86_64", "omni-0.1.9-400.x86_64.rpm"))
	makeFile(t, root, filepath.Join("SOURCES", "omni-0.1.9.tar.gz"))

	_, err := runPrune(t, bash, "9.9.9", root)
	if err == nil {
		t.Fatal("expected non-zero exit when the given version has no package")
	}
	mustExist(t, root, filepath.Join("RPMS", "x86_64", "omni-0.1.9-400.x86_64.rpm"))
	mustExist(t, root, filepath.Join("SOURCES", "omni-0.1.9.tar.gz"))
}
