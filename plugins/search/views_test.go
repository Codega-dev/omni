package main

import (
	"testing"

	"example.com/omni/plugin/plugintest"
)

// TestShippedViews_NeedNoFiles proves the plugin serves its views from the program
// alone, as its package installs it, and that all of them are valid.
func TestShippedViews_NeedNoFiles(t *testing.T) {
	plugintest.Views(t, serveSearchViews)
}
