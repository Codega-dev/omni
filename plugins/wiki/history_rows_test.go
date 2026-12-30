package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

func pastVersions() []historyRow {
	return []historyRow{
		{HistoryEntry: backend.HistoryEntry{Sha: "abc", Date: "2026-12-21T02:00:00Z", Message: "Say when to start\n\nAsked for.", Author: "Ada", Authors: []string{"Grace", "Ada"},
			Version: "v2", Before: "v1", Diff: "diff --git a/x b/x\nindex 1..2\n@@ -5 +5 @@\n+Now"}, DocVersion: "2"},
		{HistoryEntry: backend.HistoryEntry{Sha: "def", Date: "2026-12-18T16:30:00Z", Message: "Add it", Author: "Grace", Authors: []string{"Grace"}, Version: "v1", Diff: "+Then"}, DocVersion: "1", PDF: "first.pdf"},
	}
}

func TestPastRows(t *testing.T) {
	archived := []archivedPDF{
		{Name: "none.pdf", Source: sourceImported},
		{Name: "2020.pdf", Date: "2020-11-02", Version: "0.1", Source: sourceImported},
		{Name: "first.pdf", Date: "2026-12-18", Version: "1", Source: sourcePublished},
		{Name: "regen.pdf", Date: "2026-12-18", Version: "0.9", Source: sourceRegen},
	}
	all := pastRows(pastVersions(), archived, false, "", true, plugin.Window{Zone: "America/Halifax"})
	var got []string
	for _, r := range all.Rows.Rows {
		can := ""
		for _, what := range []string{"open", "restore", "save"} {
			if r.Record["can_"+what] == true {
				can += " " + what
			}
		}
		got = append(got, r.Key+"|"+r.Label+"|"+can)
	}
	if want := []string{
		"abc|2026-12-20 22:00  v2 · Grace, Ada · Say when to start| open",
		"def|2026-12-18 12:30  v1 · Grace · Add it| open restore save",
		"pdf:regen.pdf|2026-12-18  v0.9 · Regenerated PDF| save",
		"pdf:2020.pdf|2020-11-02  v0.1 · Imported PDF| save",
		"pdf:none.pdf|Imported PDF| save",
	}; !slices.Equal(got, want) {
		t.Errorf("rows:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, r := range pastRows(pastVersions(), archived, false, "", false, plugin.Window{}).Rows.Rows {
		if r.Record["can_restore"] != false {
			t.Errorf("%s: a reader is offered to restore it", r.Key)
		}
	}
	first := all.Rows.Rows[0].Record
	if first["told"] != "Say when to start\n\nAsked for.\n2026-12-20 22:00 by Grace, Ada, published by Ada · v2" || first["changes"] != "@@ -5 +5 @@\n+Now" {
		t.Errorf("the first says %q", first)
	}
	if q := all.Rows.Rows[1].Record["question"]; q != "The page as it was on 2026-12-18 12:30 goes into a new draft. What is published stays as it is until the draft is published." {
		t.Errorf("question %q", q)
	}
	part := pastRows(pastVersions(), nil, true, "Spring", true, plugin.Window{Offset: 1, Limit: 1})
	if len(part.Rows.Rows) != 1 || part.Total != 2 || part.Note != "These are the latest 2 versions; there are older ones." ||
		!strings.Contains(part.Rows.Rows[0].Record["question"].(string), "goes into the draft “Spring”.") {
		t.Errorf("a window: %+v", part)
	}
	if none := pastRows(nil, nil, false, "", true, plugin.Window{}); none.Note == "" || none.Total != 0 || none.Rows.Rows == nil {
		t.Errorf("without a version: %+v", none)
	}
}

// One window has versions from both sides of a clock change, each with the time that the
// person's clock had then.
func TestPastRows_AcrossAClockChange(t *testing.T) {
	version := func(sha, at string) historyRow {
		return historyRow{HistoryEntry: backend.HistoryEntry{Sha: sha, Date: at, Message: "Edit", Author: "Ada", Version: sha}}
	}
	got := pastRows([]historyRow{version("b", "2026-03-29T08:00:00Z"), version("a", "2026-03-28T08:00:00Z")}, nil, false, "", true, plugin.Window{Zone: "Europe/Paris"}).Rows.Rows
	if len(got) != 2 || !strings.HasPrefix(got[0].Label, "2026-03-29 10:00") || !strings.HasPrefix(got[1].Label, "2026-03-28 09:00") {
		t.Errorf("%+v", got)
	}
}

// What the page shows of a row, and passes on, is in every row's record.
func TestPageHistory_ShowsTheRecord(t *testing.T) {
	src, err := os.ReadFile("pages/page_history.glimmer.go")
	if err != nil {
		t.Fatal(err)
	}
	record := pastRows(pastVersions(), nil, false, "", true, plugin.Window{}).Rows.Rows[0].Record
	used := regexp.MustCompile(`"Column": "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1)
	for _, m := range used {
		if _, there := record[m[1]]; !there && m[1] != "note" && m[1] != "error" {
			t.Errorf("the page wants %q, which no row has", m[1])
		}
	}
	if len(used) < 10 {
		t.Errorf("only %d columns found", len(used))
	}
}

func TestE2E_HistoryRows(t *testing.T) {
	g := newGitRig(t, map[string]string{"home.md": page("Home", "Hello.")})
	g.draft(t, map[string]string{"home.md": page("Home", "Hello again.")})
	var out pastList
	if err := call(as(cam), g.s.history, map[string]any{"path": "home.md", "draft": "sop", "rows": true, "limit": 1}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 2 || len(out.Rows.Rows) != 1 || out.Rows.Rows[0].Record["version"] != ver(page("Home", "Hello again.")) {
		t.Errorf("%+v", out)
	}
	if q := out.Rows.Rows[0].Record["question"].(string); !strings.Contains(q, "into the draft “") {
		t.Errorf("question %q", q)
	}
}
