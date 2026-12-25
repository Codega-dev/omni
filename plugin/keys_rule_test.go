package plugin

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestPluginsNeverHoldTheirKey: omni replaces a plugin's key while it runs (a
// restart of omni, a rotation), so no official plugin reads it. They call omni
// through Client.Execute and Client.HTTPClient, which know the current one.
func TestPluginsNeverHoldTheirKey(t *testing.T) {
	held := regexp.MustCompile(`\bcreds\.APIKey\b|\b[cC]lient\.APIKey\(`)
	files := 0
	err := filepath.WalkDir(filepath.Join("..", "plugins"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		for i, line := range strings.Split(string(raw), "\n") {
			if held.MatchString(line) {
				t.Errorf("%s:%d reads the plugin's key: %s", path, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("%d files: %v", files, err)
	}
}
