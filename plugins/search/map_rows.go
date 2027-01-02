package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni/plugin"
)

// What the page of the map (pages/search_map.glimmer.go) shows: search.map.status and
// search.map.points answer it with "rows", in words and as rows that are ready to show.

// mapPageRequest is a call of the page's.
type mapPageRequest struct {
	mapRequest
	plugin.Window
	Rows bool `json:"rows"`
}

// mapState is how a map is, for the page.
type mapState struct {
	plugin.Rows
	BuiltAt string `json:"built_at"` // what the points are asked for again by
	About   string `json:"about"`    // a line under the title
	// Has says that there is something to see, None that there is not: then Icon, Title, Hint
	// and Action stand in its place.
	Has  bool `json:"has"`
	None bool `json:"none"`
	// Offered shows the button that builds the map again, Idle lets it be used.
	Offered  bool    `json:"offered"`
	Idle     bool    `json:"idle"`
	Building bool    `json:"building"`
	Done     float64 `json:"done"`

	Icon   string `json:"icon"`
	Title  string `json:"title"`
	Hint   string `json:"hint"`
	Action string `json:"action"`
}

// mapBlank is what stands in the place of a map.
type mapBlank struct{ Icon, Title, Hint, Action string }

// mapPoll is how many seconds the page waits before it asks again how far a build is.
const mapPoll = 1

func (s *server) mapStateOf(ctx context.Context, scope db.MapScope, w plugin.Window) (mapState, error) {
	st, err := s.mapStatusOf(ctx, scope)
	if err != nil {
		return mapState{}, err
	}
	out := mapState{BuiltAt: st.BuiltAt, Building: st.Building, Done: st.Done, Idle: !st.Building && !st.Busy, About: st.about(w)}
	if st.Building || st.Busy {
		out.Again = mapPoll
	}
	out.Has = st.Built && st.Chunks > 0
	out.None, out.Offered = !out.Has, out.Has || st.Building
	if out.None {
		b := st.blank()
		out.Icon, out.Title, out.Hint, out.Action = b.Icon, b.Title, b.Hint, b.Action
	}
	return out, nil
}

// blank says why there is nothing to see.
func (st mapStatus) blank() mapBlank {
	switch {
	case st.Building:
		return mapBlank{"hourglass_empty", "The map is being built", "It takes seconds for a small index and minutes for a large one. You need not wait here.", ""}
	case st.Error != "":
		return mapBlank{"error", "The map could not be built", st.Error, "Try again"}
	case st.Busy:
		return mapBlank{"hourglass_empty", "There is no map yet", "Another map is being built. This one can be built after it.", ""}
	case !st.Built:
		return mapBlank{"hub", "There is no map yet", "It places every passage of the index by what it means.", "Build the map"}
	}
	return mapBlank{"hub", "There is nothing on this map that you may see", "", ""}
}

// about says in a line what the map is.
func (st mapStatus) about(w plugin.Window) string {
	var parts []string
	if st.Built {
		if st.Chunks < st.Corpus {
			parts = append(parts, fmt.Sprintf("%d of %d passages, an even sample", st.Chunks, st.Corpus))
		} else {
			parts = append(parts, fmt.Sprintf("%d passages", st.Chunks))
		}
		if t, err := time.Parse(time.RFC3339, st.BuiltAt); err == nil {
			parts = append(parts, "built "+w.Time(t).Format("Jan 2, 15:04"))
		}
		if st.Changed > 0 {
			parts = append(parts, fmt.Sprintf("%d new or changed since", st.Changed))
		}
	}
	switch {
	case st.Building:
		parts = append(parts, fmt.Sprintf("building, %.0f%%", 100*st.Done))
	case st.Error != "" && st.Built:
		parts = append(parts, "the last build failed: "+st.Error)
	case st.Busy:
		parts = append(parts, "another map is being built")
	}
	return strings.Join(parts, " · ")
}

// mapRows is a window of a map's points as rows.
func (s *server) mapRows(ctx context.Context, scope db.MapScope, w plugin.Window) (plugin.Rows, error) {
	who, repos, err := s.mapViewer(ctx)
	if err != nil {
		return plugin.Rows{}, err
	}
	info, err := s.db.MapInfo(ctx, scope, who)
	if errors.Is(err, db.ErrNoMap) {
		return plugin.Rows{Rows: []plugin.Row{}}, nil
	}
	if err != nil {
		return plugin.Rows{}, err
	}
	limit := mapPageSize
	if w.Limit > 0 {
		limit = min(limit, w.Limit)
	}
	points, total, err := s.db.MapPoints(ctx, scope, who, max(w.Offset, 0), limit, mapExcerpt)
	if err != nil {
		return plugin.Rows{}, err
	}
	places, err := s.db.MapPlaces(ctx, scope, who)
	if err != nil {
		return plugin.Rows{}, err
	}
	group := mapGroups(places, repos)
	base := map[string]string{}
	for _, r := range repos {
		base[r.RepoID] = r.BaseURL
	}
	out := plugin.Rows{Rows: make([]plugin.Row, 0, len(points)), Total: total, Version: info.BuiltAt.UTC().Format(time.RFC3339Nano)}
	for _, p := range points {
		title := p.Title
		if title == "" {
			title = path.Base(p.Path)
		}
		out.Rows = append(out.Rows, plugin.Row{Key: fmt.Sprintf("%s/%s#%d", p.RepoID, p.DocID, p.Index), Label: title, Record: map[string]any{
			"x": p.At[0], "y": p.At[1], "z": p.At[2], "group": group(p.RepoID, p.Path), "text": plainLine(p.Excerpt), "path": p.Path,
			"href": buildURL(base[p.RepoID], p.Path, ""), "repo_id": p.RepoID, "doc_id": p.DocID, "chunk_index": p.Index}})
	}
	return out, nil
}

// mapGroups says what a passage is coloured by: its repository where the map has several,
// else its folder, the first below what all of them share.
func mapGroups(places []db.MapPlace, repos []db.Repo) func(repo, file string) string {
	names, ids := map[string]string{}, map[string]bool{}
	for _, r := range repos {
		names[r.RepoID] = r.DisplayName
	}
	var common []string
	for i, p := range places {
		ids[p.RepoID] = true
		dirs := folders(p.Folder)
		if i == 0 {
			common = dirs
		}
		n := 0
		for n < min(len(common), len(dirs)) && common[n] == dirs[n] {
			n++
		}
		common = common[:n]
	}
	return func(repo, file string) string {
		if len(ids) > 1 {
			if names[repo] != "" {
				return names[repo]
			}
			return repo
		}
		file = strings.Trim(file, "/")
		if dirs := folders(file[:max(0, strings.LastIndex(file, "/"))]); len(dirs) > len(common) {
			return dirs[len(common)]
		}
		return "Top level"
	}
}

func folders(dir string) []string {
	if dir = strings.Trim(dir, "/"); dir == "" {
		return nil
	}
	return strings.Split(dir, "/")
}

// plainLine is a text as a line to read, without the marks of its Markdown.
func plainLine(s string) string {
	return strings.Join(strings.Fields(strings.NewReplacer("**", "", "`", "", "#", "").Replace(s)), " ")
}

// mapLabel is a person's text as the name of its place on the map.
func mapLabel(s string) string {
	const most = 40
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= most {
		return s
	}
	return string([]rune(s)[:most-1]) + "…"
}

// mapPage answers a call of the page's with what answer makes, and reports false for a
// call that is not.
func mapPage(body []byte, answer func(db.MapScope, plugin.Window) (any, error)) (raw []byte, isPage bool, err error) {
	var req mapPageRequest
	if err := json.Unmarshal(body, &req); err != nil || !req.Rows {
		return nil, false, nil // it says what is wrong itself
	}
	scope, err := req.scope()
	if err != nil {
		return nil, true, err
	}
	out, err := answer(scope, req.Window)
	if err != nil {
		return nil, true, err
	}
	raw, err = jsonOK(out)
	return raw, true, err
}
