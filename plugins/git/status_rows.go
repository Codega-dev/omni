package main

import (
	"cmp"
	"path"
	"strconv"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// git.status with "rows" fills the page repositories (pages/repositories.glimmer.go).

// statusRows are the repositories as rows, ready to show.
func statusRows(all []repositoryStatus, w plugin.Window) map[string]any {
	part, total := plugin.Cut(all, w)
	rows := []plugin.Row{}
	for i, st := range part {
		row := st.row(w)
		row.Record["after"] = w.Offset+i > 0
		rows = append(rows, row)
	}
	return map[string]any{"rows": rows, "total": total, "listed": total > 0}
}

// name is what a person calls the repository.
func (st repositoryStatus) name() string {
	return cmp.Or(st.Repo, strings.TrimSuffix(path.Base(strings.ReplaceAll(st.URL, ":", "/")), ".git"), "Repository")
}

func (st repositoryStatus) row(w plugin.Window) plugin.Row {
	when := func(t time.Time) string { return w.Time(t).Format("2 Jan 2006, 15:04") }
	about := []string{}
	record := map[string]any{"repo": st.Repo, "more": st.Error, "state": "Up to date", "tone": "success", "resettable": false, "ask": ""}
	if s := st.Status; s != nil {
		about = append(about, s.Branch+" at "+s.Commit[:min(8, len(s.Commit))]+" “"+s.Subject+"” by "+s.Author+", "+when(s.At), counted(s.Drafts, "draft", "drafts"))
		if s.Behind > 0 {
			record["state"], record["tone"] = counted(s.Behind, "commit behind", "commits behind"), "warning"
		}
		record["resettable"] = s.Ahead > 0 || st.Error != ""
		record["ask"] = "The server's copy of " + s.Branch + " becomes what origin has. Commits that only the server has are lost; there are " + strconv.Itoa(s.Ahead) + " of them. Drafts stay."
	}
	if st.PulledAt != nil {
		about = append(about, "pulled "+when(*st.PulledAt))
	}
	if st.Error != "" {
		record["state"], record["tone"] = "Failed", "error"
	}
	return plugin.Row{Key: "repo:" + st.Repo, Label: st.name(), Detail: strings.Join(append(about, st.URL), " · "), Record: record}
}

func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
