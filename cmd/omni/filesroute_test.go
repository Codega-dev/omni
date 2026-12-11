package main

import "testing"

func TestSplitFolderFile(t *testing.T) {
	cases := []struct {
		in, folder, file string
	}{
		{"readme.md", "", "readme.md"},
		{"widgets/inputs.md", "widgets", "inputs.md"},
		{"docs/reports/q3.md", "docs/reports", "q3.md"},
	}
	for _, c := range cases {
		gotFolder, gotFile := splitFolderFile(c.in)
		if gotFolder != c.folder || gotFile != c.file {
			t.Errorf("splitFolderFile(%q) = (%q,%q), want (%q,%q)", c.in, gotFolder, gotFile, c.folder, c.file)
		}
	}
}

func TestFolderNamePath(t *testing.T) {
	idx := map[string]folderNode{
		"f1": {name: "docs", parentID: ""},
		"f2": {name: "reports", parentID: "f1"},
		"f3": {name: "q3", parentID: "f2"},
	}
	if got := folderNamePath(idx, "f3"); got != "docs/reports/q3" {
		t.Errorf("nested = %q, want docs/reports/q3", got)
	}
	if got := folderNamePath(idx, "f1"); got != "docs" {
		t.Errorf("root child = %q, want docs", got)
	}
	if got := folderNamePath(idx, ""); got != "" {
		t.Errorf("empty id = %q, want empty", got)
	}
	if got := folderNamePath(idx, "missing"); got != "" {
		t.Errorf("unknown id = %q, want empty", got)
	}
}

// TestFolderNamePath_CycleGuard ensures a malformed parent cycle terminates
// instead of looping forever.
func TestFolderNamePath_CycleGuard(t *testing.T) {
	idx := map[string]folderNode{
		"a": {name: "a", parentID: "b"},
		"b": {name: "b", parentID: "a"},
	}
	_ = folderNamePath(idx, "a") // must return, not hang
}

// TestPickCurrentFileID pins versioning policy: unconfirmed rows never
// serve, superseded rows lose to their children, latest upload wins.
func TestPickCurrentFileID(t *testing.T) {
	row := func(id, folder, sup, up string, confirmed bool) map[string]any {
		m := map[string]any{"id": id, "uploadedAt": up}
		if folder != "" {
			m["folderId"] = folder
		}
		if sup != "" {
			m["supersedesId"] = sup
		}
		if confirmed {
			m["confirmedAt"] = "2026-01-01T00:00:00Z"
		}
		return m
	}
	cands := []any{
		row("v1", "", "", "2026-01-01T00:00:00Z", true),
		row("v2", "", "v1", "2026-01-02T00:00:00Z", true),
		row("v3", "", "v2", "2026-01-03T00:00:00Z", false), // unconfirmed child
	}
	if got := pickCurrentFileID(cands, "", nil); got != "v2" {
		t.Errorf("got %q, want v2 (v1 superseded, v3 unconfirmed)", got)
	}
	// Foldered: wrong-folder rows never match, even when newer.
	folders := map[string]folderNode{"f1": {name: "docs"}}
	mixed := []any{
		row("other", "f9", "", "2026-02-01T00:00:00Z", true),
		row("v1", "f1", "", "2026-01-01T00:00:00Z", true),
		row("v2", "f1", "v1", "2026-01-02T00:00:00Z", true),
	}
	if got := pickCurrentFileID(mixed, "docs", folders); got != "v2" {
		t.Errorf("got %q, want v2", got)
	}
	if got := pickCurrentFileID(mixed, "nope", folders); got != "" {
		t.Errorf("got %q, want empty for unknown folder", got)
	}
}
