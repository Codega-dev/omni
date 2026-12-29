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
// Reads call git.ls (one call for the whole tree) and git.read; saves call
// git.commit (atomic multi-file, with stale checks) or git.write (which forks
// a draft worktree off the default branch); drafts map to git.worktrees.*.
//
// **invariant:** baseURL is a valid scheme+host with no trailing slash.
type GitContentSource struct {
	baseURL  string // e.g. http://localhost:8080
	worktree string // "" = default branch
	http     *http.Client
	// Repo is the git plugin's repository, "" for its first. Set it before use.
	Repo string
}

// NewGitContentSource builds a GitContentSource that calls the git plugin
// through the server omni talks to, as the wiki plugin itself. worktree selects
// the git worktree to read from; empty means the default branch.
func NewGitContentSource(omni *plugin.Client, worktree string) (*GitContentSource, error) {
	u, err := url.Parse(strings.TrimSpace(omni.Endpoint()))
	if err != nil {
		return nil, fmt.Errorf("wikigit: parse endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("wikigit: endpoint %q needs a scheme and host", omni.Endpoint())
	}
	return &GitContentSource{
		baseURL:  u.Scheme + "://" + u.Host,
		worktree: worktree,
		http:     omni.HTTPClient(30 * time.Second),
	}, nil
}

// Listing is every tracked file at a worktree's HEAD, split into pages
// (.md) and everything else, with the commit it was read at.
type Listing struct {
	Head   string
	Pages  []FileMeta
	Assets []FileMeta
}

// Capabilities declares everything: the git plugin serves it all.
func (g *GitContentSource) Capabilities() []Capability {
	return []Capability{CapReader, CapVersions, CapCommit, CapDrafts, CapPublish, CapDraftFiles, CapBlobs}
}

var _ interface {
	Store
	Versions
	Committer
	Drafter
	Publisher
	DraftFiles
	Blobs
} = (*GitContentSource)(nil)

// List enumerates all .md files with one git.ls call. Each Version is the
// file's blob id, so reload skips every file whose bytes are unchanged.
func (g *GitContentSource) List(ctx context.Context) ([]FileMeta, error) {
	l, err := g.Listing(ctx)
	if err != nil {
		return nil, err
	}
	return l.Pages, nil
}

// Assets enumerates every tracked file that is not a .md page (images and
// other data files), with its blob id.
func (g *GitContentSource) Assets(ctx context.Context) ([]FileMeta, error) {
	l, err := g.Listing(ctx)
	if err != nil {
		return nil, err
	}
	return l.Assets, nil
}

// Listing lists the whole tree with one git.ls call.
//
// **Ensures:** every FileMeta.Version is a blob id; paths are repo-relative
// with forward slashes.
func (g *GitContentSource) Listing(ctx context.Context) (Listing, error) {
	return g.ls(ctx, "")
}

func (g *GitContentSource) ls(ctx context.Context, prefix string) (Listing, error) {
	var resp struct {
		Head  string `json:"head"`
		Files []struct {
			Path    string `json:"path"`
			Version string `json:"version"`
		} `json:"files"`
	}
	req := map[string]any{"worktree": g.worktree}
	if prefix != "" {
		req["prefix"] = prefix
	}
	if err := g.call(ctx, "git.ls", req, &resp); err != nil {
		return Listing{}, err
	}
	out := Listing{Head: resp.Head}
	for _, f := range resp.Files {
		m := FileMeta{Path: f.Path, Version: f.Version}
		if strings.HasSuffix(f.Path, ".md") {
			out.Pages = append(out.Pages, m)
		} else {
			out.Assets = append(out.Assets, m)
		}
	}
	return out, nil
}

// Head returns the commit the worktree is at. It asks git.ls for a prefix
// no path has, so only the head comes back.
func (g *GitContentSource) Head(ctx context.Context) (string, error) {
	l, err := g.ls(ctx, "\x00head")
	if err != nil {
		return "", err
	}
	return l.Head, nil
}

// ReadVersion reads the blob with the given version (git.read {version}).
func (g *GitContentSource) ReadVersion(ctx context.Context, version string) ([]byte, error) {
	var resp struct {
		ContentB64 string `json:"content_b64"`
	}
	if err := g.call(ctx, "git.read", map[string]any{"version": version}, &resp); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(resp.ContentB64)
	if err != nil {
		return nil, fmt.Errorf("wikigit: decode version %s: %w", version, err)
	}
	return data, nil
}

// Commit sends one git.commit: all ops, one commit, one push, with the
// caller's authorship forwarded. Every status is returned as data; any other
// failure is an error.
//
// **Requires:** req.Message is non-blank and req.Ops is non-empty (unless
// req.AllowEmpty on a new draft, or req.MergeTrunk).
func (g *GitContentSource) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	type wireOp struct {
		Op         string  `json:"op"`
		Path       string  `json:"path"`
		ContentB64 *string `json:"content_b64,omitempty"`
		Base       *string `json:"base,omitempty"`
	}
	ops := make([]wireOp, 0, len(req.Ops))
	for _, o := range req.Ops {
		w := wireOp{Op: o.Op, Path: o.Path, Base: o.Base}
		if o.Op == OpWrite {
			enc := base64.StdEncoding.EncodeToString(o.Content)
			w.ContentB64 = &enc
		}
		ops = append(ops, w)
	}
	body := map[string]any{
		"worktree": req.Worktree,
		"message":  req.Message,
		"ops":      ops,
	}
	if req.From != "" {
		body["from"] = req.From
	}
	if req.ExpectHead != "" {
		body["expect_head"] = req.ExpectHead
	}
	if req.DraftName != "" {
		body["draft_name"] = req.DraftName
	}
	if req.AllowEmpty {
		body["allow_empty"] = true
	}
	if req.MergeTrunk != "" {
		body["merge_trunk"] = req.MergeTrunk
	}
	if name, email := authorOf(ctx); name != "" || email != "" {
		body["author_name"] = name
		body["author_email"] = email
	}
	var res CommitResult
	if err := g.call(ctx, "git.commit", body, &res); err != nil {
		return CommitResult{}, err
	}
	return res, nil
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
func (g *GitContentSource) WriteFile(ctx context.Context, worktree, path, fileID, sha256, message string) (string, error) {
	var resp struct {
		Worktree string `json:"worktree"`
		Commit   string `json:"commit"`
	}
	body := map[string]any{
		"worktree": worktree,
		"path":     path,
		"file_id":  fileID,
		"sha256":   sha256,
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

// CreateDraft opens an empty draft named name through git.commit with
// allow_empty, so the git plugin records the caller as its creator exactly as
// a save does (the author forwarded from ctx) and the draft has a first commit
// of its own.
//
// **Requires:** name is non-blank.
// **Ensures:** the draft's draft.json names the caller (their email, else
// their user id) as creator and name as its name.
// **On error:** a refused name or a git failure; no draft is left behind.
func (g *GitContentSource) CreateDraft(ctx context.Context, name string) (Draft, error) {
	res, err := g.Commit(ctx, CommitRequest{Message: name, DraftName: name, AllowEmpty: true})
	if err != nil {
		return Draft{}, err
	}
	if res.Status != StatusCommitted || res.Worktree == "" {
		return Draft{}, fmt.Errorf("wikigit: create draft %q: the git plugin answered %q", name, res.Status)
	}
	return Draft{ID: res.Worktree, Name: name}, nil
}

// Publish lands a draft on trunk through git.publish, only if the draft is
// still at req.ExpectHead and (when set) origin's trunk at req.ExpectTrunk.
// The draft and its details are deleted once the publish lands, unless
// req.KeepDraft.
//
// **Requires:** req.Draft and req.ExpectHead are non-empty.
// **Ensures:** a published, moved, trunk_moved or conflict answer is returned
// as data; nothing is published unless Status is PublishPublished.
// **On any other failure (an unknown draft, a rejected push):** the git
// plugin's error; trunk is unchanged and the draft is kept.
func (g *GitContentSource) Publish(ctx context.Context, req PublishRequest) (PublishResult, error) {
	body := map[string]any{
		"worktree":     req.Draft,
		"expect_head":  req.ExpectHead,
		"delete_after": !req.KeepDraft,
	}
	if req.ExpectTrunk != "" {
		body["expect_trunk"] = req.ExpectTrunk
	}
	if req.Message != "" {
		body["message"] = req.Message
	}
	if name, email := authorOf(ctx); name != "" || email != "" {
		body["author_name"] = name
		body["author_email"] = email
	}
	var res PublishResult
	if err := g.call(ctx, "git.publish", body, &res); err != nil {
		return PublishResult{}, err
	}
	switch res.Status {
	case PublishPublished, PublishMoved, PublishTrunkMoved, PublishConflict:
		return res, nil
	}
	return PublishResult{}, fmt.Errorf("wikigit: publish %q: the git plugin answered %q", req.Draft, res.Status)
}

// Changes lists a draft's own changes since its merge base with trunk
// (git.changes), with the draft and trunk commits they were read at.
//
// **Requires:** draft names an existing draft.
// **On error:** an unknown draft or a git failure.
func (g *GitContentSource) Changes(ctx context.Context, draft string) (Changes, error) {
	var res Changes
	if err := g.call(ctx, "git.changes", map[string]any{"worktree": draft}, &res); err != nil {
		return Changes{}, err
	}
	if res.Head == "" || res.Trunk == "" || res.Base == "" {
		return Changes{}, fmt.Errorf("wikigit: changes of %q: the git plugin answered no head, trunk or base", draft)
	}
	return res, nil
}

// DraftDetails reads a draft's draft.json from its details branch
// (git.drafts.meta.read).
//
// **Ensures:** a draft with no details, or no draft.json, yields the zero
// DraftDetails (Creator "").
// **On error:** an unknown draft, a git failure, or a draft.json that is not
// JSON.
func (g *GitContentSource) DraftDetails(ctx context.Context, draft string) (DraftDetails, error) {
	st, err := g.ReadMeta(ctx, draft, MetaPick{Names: []string{"draft.json"}})
	if err != nil {
		return DraftDetails{}, err
	}
	raw, ok := st.Files["draft.json"]
	if !ok {
		return DraftDetails{}, nil
	}
	var d DraftDetails
	if err := json.Unmarshal(raw, &d); err != nil {
		return DraftDetails{}, fmt.Errorf("wikigit: details of %q: %w", draft, err)
	}
	return d, nil
}

// ReadMeta reads the files pick names from a draft's details branch
// (git.drafts.meta.read).
//
// **Ensures:** a draft with no details branch yields Version "" and no files;
// a picked name that does not exist is absent.
// **On error:** an unknown draft, a git failure, or a file that is not base64.
func (g *GitContentSource) ReadMeta(ctx context.Context, draft string, pick MetaPick) (MetaState, error) {
	var res struct {
		Version string            `json:"version"`
		Files   map[string]string `json:"files"`
	}
	body := map[string]any{"worktree": draft}
	if pick.Names != nil {
		body["names"] = pick.Names
	}
	if pick.Prefix != "" {
		body["prefix"] = pick.Prefix
	}
	if err := g.call(ctx, "git.drafts.meta.read", body, &res); err != nil {
		return MetaState{}, err
	}
	st := MetaState{Version: res.Version, Files: make(map[string][]byte, len(res.Files))}
	for name, enc := range res.Files {
		raw, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			return MetaState{}, fmt.Errorf("wikigit: decode details file %s of %q: %w", name, draft, err)
		}
		st.Files[name] = raw
	}
	return st, nil
}

// WriteMeta applies ops to a draft's details as one commit
// (git.drafts.meta.write). base is the Version the caller read ("" = no
// details yet); nil does not check, which is what an append wants. A stale
// base is an answer (MetaStale with the current Version), not an error.
//
// **Requires:** at least one op.
// **On error:** an unknown draft, a malformed op or a git failure; nothing
// was written.
func (g *GitContentSource) WriteMeta(ctx context.Context, draft string, base *string, ops []MetaOp) (MetaWriteResult, error) {
	type wireOp struct {
		Op         string  `json:"op"`
		Name       string  `json:"name"`
		ContentB64 *string `json:"content_b64,omitempty"`
	}
	wire := make([]wireOp, 0, len(ops))
	for _, o := range ops {
		w := wireOp{Op: o.Op, Name: o.Name}
		if o.Op != MetaDelete {
			enc := base64.StdEncoding.EncodeToString(o.Content)
			w.ContentB64 = &enc
		}
		wire = append(wire, w)
	}
	body := map[string]any{"worktree": draft, "ops": wire}
	if base != nil {
		body["base"] = *base
	}
	if name, email := authorOf(ctx); name != "" || email != "" {
		body["author_name"] = name
		body["author_email"] = email
	}
	var res MetaWriteResult
	if err := g.call(ctx, "git.drafts.meta.write", body, &res); err != nil {
		return MetaWriteResult{}, err
	}
	if res.Status != MetaWritten && res.Status != MetaStale {
		return MetaWriteResult{}, fmt.Errorf("wikigit: write details of %q: the git plugin answered %q", draft, res.Status)
	}
	return res, nil
}

// Drafts lists every draft with its details (git.drafts.list).
//
// **Ensures:** a draft whose draft.json is missing or not JSON has the zero
// Details.
// **On error:** a git failure; no partial list.
func (g *GitContentSource) Drafts(ctx context.Context) ([]DraftRow, error) {
	var res struct {
		Drafts []struct {
			DraftRow
			Details json.RawMessage `json:"details"`
		} `json:"drafts"`
	}
	if err := g.call(ctx, "git.drafts.list", map[string]any{}, &res); err != nil {
		return nil, err
	}
	out := make([]DraftRow, 0, len(res.Drafts))
	for _, d := range res.Drafts {
		row := d.DraftRow
		if len(d.Details) > 0 {
			if err := json.Unmarshal(d.Details, &row.Details); err != nil {
				log.Printf("wikigit: details of %q: %v", row.ID, err)
				row.Details = DraftDetails{}
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (g *GitContentSource) DiscardDraft(ctx context.Context, draftID string) error {
	return g.call(ctx, "git.worktrees.delete", map[string]any{"worktree": draftID}, nil)
}

// logEntry is a commit as git.log answers it.
type logEntry struct {
	Sha     string `json:"sha"`
	Date    string `json:"date"`
	Message string `json:"message"`
	Author  string `json:"author"`
}

func (g *GitContentSource) log(ctx context.Context, worktree, path string, limit int) ([]logEntry, error) {
	var out struct {
		History []logEntry `json:"history"`
	}
	err := g.call(ctx, "git.log", map[string]any{"worktree": worktree, "path": path, "limit": limit}, &out)
	return out.History, err
}

// Changed implements Versions with one git.log.
func (g *GitContentSource) Changed(ctx context.Context, worktree, path string) (time.Time, error) {
	logged, err := g.log(ctx, worktree, path, 1)
	if err != nil || len(logged) == 0 {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, logged[0].Date)
}

// History returns path's commits with per-commit diffs via git.log and
// git.show, newest first.
func (g *GitContentSource) History(ctx context.Context, worktree, path string, limit int) ([]HistoryEntry, error) {
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	logged, err := g.log(ctx, worktree, path, limit)
	if err != nil {
		return nil, err
	}
	out := make([]HistoryEntry, 0, len(logged))
	for _, c := range logged {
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
		out = append(out, HistoryEntry{Sha: c.Sha, Date: c.Date, Message: c.Message, Author: c.Author, Diff: diff})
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
	if err == nil && g.Repo != "" {
		raw, err = withRepo(raw, g.Repo)
	}
	if err != nil {
		return fmt.Errorf("wikigit: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(plugin.AsSelf(ctx), http.MethodPost,
		g.baseURL+"/plugin/"+handler, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("wikigit: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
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

// withRepo adds the git plugin's "repo" to a request body.
func withRepo(body []byte, repo string) ([]byte, error) {
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	name, err := json.Marshal(repo)
	if err != nil {
		return nil, err
	}
	fields["repo"] = name
	return json.Marshal(fields)
}
