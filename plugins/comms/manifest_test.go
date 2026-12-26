package main

import (
	"testing"

	"example.com/omni/plugin/plugintest"
)

// TestManifest_NeedsNoFiles proves the plugin announces its whole manifest from the
// program alone, as its package installs it.
func TestManifest_NeedsNoFiles(t *testing.T) {
	plugintest.Manifest(t, permissionsTxt, rolesTxt)
}
