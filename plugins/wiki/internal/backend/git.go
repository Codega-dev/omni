package backend

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// GitContentSource reads from and writes to the git plugin running behind
// the omni server. All file operations go through the git plugin's HTTP
// handlers, so this backend works regardless of whether the wiki plugin
// and git plugin share a host.
//
// Reads call git.readdir (recursively) and git.read; writes call git.write
// (which forks a draft worktree off the default branch); drafts map to
// git.worktrees.*.
//
// **invariant:** baseURL is a valid scheme+host with no trailing slash.
type GitContentSource struct {
	baseURL  string // e.g. http://localhost:8080
	apiKey   string
	worktree string // "" = default branch
	http     *http.Client
}

// NewGitContentSource builds a GitContentSource that calls the git plugin
// at the server derived from omniEndpoint. worktree selects the git worktree
// to read from; empty means the default branch.
func NewGitContentSource(omniEndpoint, apiKey, worktree string) (*GitContentSource, error) {
	u, err := url.Parse(strings.TrimSpace(omniEndpoint))
	if err != nil {
		return nil, fmt.Errorf("wikigit: parse endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("wikigit: endpoint %q needs a scheme and host", omniEndpoint)
	}
	return &GitContentSource{
		baseURL:  u.Scheme + "://" + u.Host,
		apiKey:   apiKey,
		worktree: worktree,
		http:     &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// List enumerates all .md files by recursively calling git.readdir.
func (g *GitContentSource) List(ctx context.Context) ([]FileMeta, error) {
	return g.listDir(ctx, "")
}

func (g *GitContentSource) listDir(ctx context.Context, dir string) ([]FileMeta, error) {
	var resp struct {
		Entries []struct {
			Name     string    `json:"name"`
			IsDir    bool      `json:"isDir"`
			Modified time.Time `json:"modified"`
		} `json:"entries"`
	}
	if err := g.call(ctx, "git.readdir", map[string]any{
		"worktree": g.worktree,
		"path":     dir,
	}, &resp); err != nil {
		return nil, err
	}
	var out []FileMeta
	for _, e := range resp.Entries {
		var fullPath string
		if dir == "" {
			fullPath = e.Name
		} else {
			fullPath = dir + "/" + e.Name
		}
		if e.IsDir {
			sub, err := g.listDir(ctx, fullPath)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		} else if strings.HasSuffix(e.Name, ".md") {
			// git.readdir reports the worktree mtime, which the git plugin bumps
			// only when a pull changes the file. Use it as the version token so
			// reload skips unchanged files instead of re-reading the whole tree
			// on every git.changed event. A zero mtime yields an empty token,
			// which reload treats as "always re-read" — the safe fallback.
			out = append(out, FileMeta{Path: fullPath, ModTime: e.Modified, Version: gitVersion(e.Modified)})
		}
	}
	return out, nil
}

// gitVersion turns a worktree mtime into an opaque content-version token. A
// zero time (the git plugin reported none) yields "" so reload always re-reads
// rather than trusting a bogus token.
func gitVersion(mod time.Time) string {
	if mod.IsZero() {
		return ""
	}
	return mod.UTC().Format(time.RFC3339Nano)
}

// Read fetches the content of a single file via git.read.
func (g *GitContentSource) Read(ctx context.Context, path string) ([]byte, error) {
	var resp struct {
		ContentB64 string `json:"content_b64"`
	}
	if err := g.call(ctx, "git.read", map[string]any{
		"worktree": g.worktree,
		"path":     path,
	}, &resp); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(resp.ContentB64)
	if err != nil {
		return nil, fmt.Errorf("wikigit: decode content for %s: %w", path, err)
	}
	return data, nil
}

func (g *GitContentSource) Write(ctx context.Context, worktree, path string, content []byte, message string) (string, error) {
	var resp struct {
		Worktree string `json:"worktree"`
		Commit   string `json:"commit"`
	}
	body := map[string]any{
		"worktree":    worktree,
		"path":        path,
		"content_b64": base64.StdEncoding.EncodeToString(content),
		"message":     message,
	}
	// Forward the end-user identity so commits carry their authorship, not
	// the wiki plugin's. The git plugin falls back to its own derivation
	// when these are absent.
	if name, email := authorOf(ctx); name != "" || email != "" {
		body["author_name"] = name
		body["author_email"] = email
	}
	if err := g.call(ctx, "git.write", body, &resp); err != nil {
		return "", err
	}
	if resp.Worktree == "" {
		return worktree, nil
	}
	return resp.Worktree, nil
}

// Stat reports whether path exists in worktree and, when it does, the
// lower-case hex sha256 of its bytes, via git.stat (no bytes sent).
func (g *GitContentSource) Stat(ctx context.Context, worktree, path string) (exists bool, sha256 string, err error) {
	var resp struct {
		Exists bool   `json:"exists"`
		Sha256 string `json:"sha256"`
	}
	if err := g.call(ctx, "git.stat", map[string]any{
		"worktree": worktree,
		"path":     path,
	}, &resp); err != nil {
		return false, "", err
	}
	return resp.Exists, resp.Sha256, nil
}

// WriteFile has the git plugin commit the bytes of the Files upload fileID
// as path (git.write with file_id), so no image byte crosses the plugin
// channel. It forwards the author as Write does and answers the worktree the
// content landed in, forking one off the default branch when worktree is "".
func (g *GitContentSource) WriteFile(ctx context.Context, worktree, path, fileID, message string) (string, error) {
	var resp struct {
		Worktree string `json:"worktree"`
		Commit   string `json:"commit"`
	}
	body := map[string]any{
		"worktree": worktree,
		"path":     path,
		"file_id":  fileID,
		"message":  message,
	}
	// Forward the end-user identity so commits carry their authorship, not
	// the wiki plugin's. The git plugin falls back to its own derivation
	// when these are absent.
	if name, email := authorOf(ctx); name != "" || email != "" {
		body["author_name"] = name
		body["author_email"] = email
	}
	if err := g.call(ctx, "git.write", body, &resp); err != nil {
		return "", err
	}
	if resp.Worktree == "" {
		return worktree, nil
	}
	return resp.Worktree, nil
}

// Export has the git plugin copy path's bytes from worktree into Files
// storage in groupID (git.export), answering the Files row id. missing
// reports a path that does not exist in that worktree; no bytes cross the
// plugin channel.
func (g *GitContentSource) Export(ctx context.Context, worktree, path, groupID string) (fileID string, missing bool, err error) {
	var resp struct {
		FileID  string `json:"file_id"`
		Missing bool   `json:"missing"`
	}
	if err := g.call(ctx, "git.export", map[string]any{
		"worktree": worktree,
		"path":     path,
		"group_id": groupID,
	}, &resp); err != nil {
		return "", false, err
	}
	if resp.Missing {
		return "", true, nil
	}
	return resp.FileID, false, nil
}

func (g *GitContentSource) Delete(ctx context.Context, path string) error {
	return g.call(ctx, "git.remove", map[string]any{
		"worktree": g.worktree,
		"path":     path,
	}, nil)
}

func (g *GitContentSource) ListDrafts(ctx context.Context) ([]Draft, error) {
	var resp struct {
		Worktrees []struct {
			ID     string `json:"id"`
			Branch string `json:"branch"`
		} `json:"worktrees"`
	}
	if err := g.call(ctx, "git.worktrees.list", map[string]any{}, &resp); err != nil {
		return nil, err
	}
	out := make([]Draft, 0, len(resp.Worktrees))
	for _, wt := range resp.Worktrees {
		name := wt.Branch
		if name == "" {
			name = wt.ID
		}
		out = append(out, Draft{ID: wt.ID, Name: name})
	}
	return out, nil
}

func (g *GitContentSource) CreateDraft(ctx context.Context, name string) (Draft, error) {
	var resp struct {
		Worktree string `json:"worktree"`
	}
	if err := g.call(ctx, "git.worktrees.create", map[string]any{"name": name}, &resp); err != nil {
		return Draft{}, err
	}
	if resp.Worktree == "" {
		return Draft{}, fmt.Errorf("wikigit: create draft %q returned no worktree", name)
	}
	return Draft{ID: resp.Worktree, Name: name}, nil
}

// PublishDraft merges the draft into the default branch through the git
// plugin and deletes it once the merge has landed.
//
// **Requires:** draftID names an existing draft.
// **Ensures:** nil only when the git plugin reports the merge landed (merged
// and pushed to origin); the draft is then deleted.
// **On conflict:** returns an error naming the conflicted files; main is left
// clean and the draft is kept.
// **On any other failure (including a rejected push):** returns the git
// plugin's error; the draft is kept.
func (g *GitContentSource) PublishDraft(ctx context.Context, draftID string) error {
	var res struct {
		Merged   bool     `json:"merged"`
		Conflict bool     `json:"conflict"`
		Files    []string `json:"files"`
	}
	if err := g.call(ctx, "git.worktrees.merge", map[string]any{
		"worktree":     draftID,
		"delete_after": true,
	}, &res); err != nil {
		return err
	}
	if res.Conflict {
		if len(res.Files) == 0 {
			return fmt.Errorf("wikigit: publish %q conflicts with the published pages; the draft was kept", draftID)
		}
		return fmt.Errorf("wikigit: publish %q conflicts with the published pages in %s; the draft was kept",
			draftID, strings.Join(res.Files, ", "))
	}
	if !res.Merged {
		return fmt.Errorf("wikigit: publish %q: the git plugin did not report a merge; the draft was kept", draftID)
	}
	return nil
}

func (g *GitContentSource) DiscardDraft(ctx context.Context, draftID string) error {
	return g.call(ctx, "git.worktrees.delete", map[string]any{"worktree": draftID}, nil)
}

// History returns path's commits with per-commit diffs via git.log and
// git.show, newest first.
func (g *GitContentSource) History(ctx context.Context, worktree, path string, limit int) ([]HistoryEntry, error) {
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	var logged struct {
		History []struct {
			Sha     string `json:"sha"`
			Date    string `json:"date"`
			Message string `json:"message"`
		} `json:"history"`
	}
	if err := g.call(ctx, "git.log", map[string]any{
		"worktree": worktree,
		"path":     path,
		"limit":    limit,
	}, &logged); err != nil {
		return nil, err
	}
	out := make([]HistoryEntry, 0, len(logged.History))
	for _, c := range logged.History {
		var shown struct {
			Diff string `json:"diff"`
		}
		diff := ""
		if err := g.call(ctx, "git.show", map[string]any{
			"worktree": worktree,
			"sha":      c.Sha,
			"path":     path,
		}, &shown); err != nil {
			// A commit whose diff fails still reports its metadata; the
			// panel shows the message with an empty diff.
			log.Printf("wikigit: show %s %s: %v", c.Sha, path, err)
		} else {
			diff = shown.Diff
		}
		out = append(out, HistoryEntry{Sha: c.Sha, Date: c.Date, Message: c.Message, Diff: diff})
	}
	return out, nil
}

// authorOf derives commit authorship from the server-vouched identity on
// ctx, mirroring the git plugin's own derivation. Empty identity yields
// empty strings and the git plugin falls back as usual.
//
// **invariant:** never reads identity from a request body — ctx only.
func authorOf(ctx context.Context) (name, email string) {
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok {
		return "", ""
	}
	email = id.Email
	if at := strings.IndexByte(email, '@'); at > 0 {
		name = email[:at]
	}
	if name == "" {
		name = id.UserID
	}
	return name, email
}

// call POSTs body as JSON to /plugin/{handler} and decodes the response into
// result. Mirrors the GitFS.call pattern in garnish/widgets/files_git.go.
func (g *GitContentSource) call(ctx context.Context, handler string, body, result any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("wikigit: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		g.baseURL+"/plugin/"+handler, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("wikigit: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.apiKey)
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("wikigit: %s: %w", handler, err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("wikigit: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusBadGateway {
			var e struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(payload, &e) == nil && e.Message != "" {
				return fmt.Errorf("wikigit: %s: %s", handler, e.Message)
			}
		}
		return fmt.Errorf("wikigit: %s: server %d: %s",
			handler, resp.StatusCode, strings.TrimSpace(string(payload)))
	}
	if result != nil {
		if err := json.Unmarshal(payload, result); err != nil {
			return fmt.Errorf("wikigit: decode response: %w", err)
		}
	}
	return nil
}
