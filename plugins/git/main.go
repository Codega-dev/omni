// Command git is the reference git-backed file plugin. It clones a git
// repository, serves its files (via real worktrees, so a read is a
// plain file read), and lets clients edit through draft worktrees that
// merge back into the default branch — all behind the codegen server's
// reverse-RPC proxy.
//
// It is a conceptual *superset of the file protocol*: read / write /
// list / delete, plus worktree management (list / create / delete /
// merge). The server routes /plugin/git.* calls here; the plugin reads
// the verified user from the request envelope (plugin.IdentityFromContext)
// for commit authorship and the worktree id.
//
// Handlers:
//
//	git.read              { worktree?, path?, version? }      -> { content_b64, version }
//	git.ls                { worktree?, prefix? }              -> { head, files: [{path, version, size}] }
//	git.changes           { worktree }                        -> { head, trunk, base, files: [{path, status, version, old_version}] }
//	git.write             { worktree?, path, content_b64 | file_id, message, author_name?, author_email? } -> { worktree, commit }
//	git.stat              { worktree?, path }                 -> { exists, size, sha256 }
//	git.export            { worktree?, path, group_id }       -> { file_id, sha256, size } | { missing: true }
//	git.worktrees.list    {}                                  -> { worktrees: [...] }
//	git.worktrees.create  { from?, name }                     -> { worktree }
//	git.worktrees.delete  { worktree }                        -> { ok }
//	git.worktrees.merge   { worktree, delete_after?, author_name?, author_email? } -> MergeResult
//	git.log               { worktree?, path, limit? }   -> { history: [{sha, date, message}] }
//	git.show              { worktree?, sha, path }      -> { diff }
//
// Writing with no worktree branches off the default branch and returns
// the new worktree id (username-<slug of message>). A merge conflict
// returns the conflicted files; resolution is out of band for v1. A landed
// merge also publishes git.changed.
//
// Configuration comes from /etc/omni/git-plugin.ini (production) or
// configs/git-plugin.ini (dev fallback), read directly — never from the
// environment. There is no API key to manage: the plugin runs on the server's
// host and gets an ephemeral key from the loopback-only /plugin/bootstrap
// endpoint at startup. The ssh command is derived at startup from
// GIT_SSH_KEY (ssh -i ...) and passed to git as core.sshCommand.
//
//	go run . # with configs/git-plugin.ini filled in
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"example.com/omni-plugin-git/gitrepo"
	"example.com/omni/plugin"
)

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])

	// Non-secret config first: ini file or hardcoded dev defaults.
	// The environment is ignored for configured keys.
	cfg, cfgReason := loadGitConfig()

	creds, err := plugin.Connect("git-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, plugin.ReadSecrets(plugin.SecretsPaths("git-plugin", repoAnchor)...), os.Args[1:]))
	if err != nil {
		log.Fatalf("git plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("git plugin: %v", err)
	}
	p.Name = "git"
	// The plugin's vocabulary is one channel: git.changed, published after
	// a pull moves the default branch. Declaring it is what lets the wiki
	// subscribe (with a subscribe grant on channel:git.changed, in its
	// manifest) and this plugin publish (granted by the fragment approval).
	p.Schema = "channel git.changed \"Fired after a pull or a publish moves a repository's default branch; subscribers re-read\" {\n  access granted\n}\n"
	// Declared manifest (permissions.txt beside the binary or module root):
	// what this plugin needs beyond its own fragment tables. Announced at
	// registration and recorded on the Plugins row; an operator approves
	// it through an AccessRequests ticket.
	if grants, err := plugin.PermissionsFromDir(""); err != nil {
		log.Printf("git plugin: permissions: %v", err)
	} else {
		p.Permissions = grants
	}
	// Role templates (roles.txt beside the binary or module root): the
	// tenant roles instantiated per group when the operator enables the
	// module for it. Announced at registration and recorded as
	// declared_roles; never instantiated at root.
	if roles, err := plugin.RolesFromDir(""); err != nil {
		log.Printf("git plugin: roles: %v", err)
	} else {
		p.SetRoles(roles)
	}
	// Stateful: this plugin owns the repo, so it must be the sole
	// registrant for its handlers.
	p.HandlerMode = plugin.ModeExclusive

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if derr := declareConfig(p, cfg); derr != nil {
		// Missing schema ini (wrong working directory, undeployed
		// file) never fixes itself — register dark with the reason.
		log.Printf("git plugin: config schema: %v — registering as unconfigured", derr)
		if err := p.RunUnconfigured(ctx, "config schema: %v", derr); err != nil && err != context.Canceled {
			log.Fatalf("git plugin: %v", err)
		}
		return
	}

	// Missing repo config is not something a restart fixes, so report it
	// over the registration connection instead of crash-looping unseen.
	if cfgReason != "" {
		log.Printf("git plugin: %s — registering as unconfigured", cfgReason)
		if err := p.RunUnconfigured(ctx, "%s", cfgReason); err != nil && err != context.Canceled {
			log.Fatalf("git plugin: %v", err)
		}
		return
	}
	repoURL := cfg.RepoURL
	repoDir := cfg.RepoDir

	// SSH auth (recommended): when GIT_SSH_KEY names a private key, drive
	// git's ssh transport with it explicitly, so no secret ever rides in
	// GIT_REPO_URL (and thus never reaches the logs or .git/config). The
	// host key is trusted on first use. The command goes in as git config,
	// not environment: git prefers its own GIT_SSH_COMMAND, so operators
	// preferring an agent or ~/.ssh/config set that and it wins.
	sshCommand := ""
	if key := cfg.SSHKey; key != "" {
		sshCommand = "ssh -i " + key + " -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new"
	}

	log.Printf("git plugin: cloning/opening %s under %s ...", gitrepo.RedactURL(repoURL), repoDir)
	repo, err := gitrepo.Open(gitrepo.Config{
		URL:         repoURL,
		Dir:         repoDir,
		DraftPrefix: cfg.DraftPrefix,
		SSHCommand:  sshCommand,
	})
	if err != nil {
		log.Fatalf("git plugin: open repo: %v", err)
	}
	log.Printf("git plugin: ready on branch %q", repo.DefaultBranch())

	srv := &server{repo: repo, files: pluginFileStore{p: p}, changed: func(ctx context.Context) {
		publishChanged(ctx, p, repo)
	}}
	p.Handle("git.read", srv.read)
	p.Handle("git.readdir", srv.readdir)
	p.Handle("git.ls", srv.ls)
	p.Handle("git.changes", srv.changes)
	p.Handle("git.write", srv.write)
	p.Handle("git.remove", srv.remove)
	p.Handle("git.rename", srv.rename)
	p.Handle("git.worktrees.list", srv.list)
	p.Handle("git.worktrees.create", srv.create)
	p.Handle("git.worktrees.delete", srv.del)
	p.Handle("git.worktrees.merge", srv.merge)
	p.Handle("git.log", srv.log)
	p.Handle("git.show", srv.show)
	p.Handle("git.stat", srv.stat)
	p.Handle("git.export", srv.export)
	p.Handle("git.views.describe", serveGitViews)

	// Periodic fast-forward pull — assume many editors upstream. Publishes
	// gitChangedEvent on every pull that advances the branch so subscribers
	// (e.g. the wiki plugin) refresh on real changes without polling.
	go pullLoop(ctx, p, repo, pullInterval(cfg))

	// Sweep expired exports: one sweep at startup, then every hour until
	// the plugin's context ends. Runs in its own goroutine so startup is
	// never blocked on Files storage.
	go func() {
		for {
			n, err := sweepExports(ctx, srv.files, time.Now())
			if err != nil {
				log.Printf("git plugin: export sweep: %v", err)
			}
			if n > 0 {
				log.Printf("git plugin: export sweep deleted %d row(s)", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()

	log.Printf("git plugin: connecting to %s", creds.Endpoint)
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("git plugin: %v", err)
	}
}

// server holds the shared repo the handlers operate on and the Files
// storage surface the file_id and export paths move bytes through.
type server struct {
	repo  *gitrepo.Repo
	files fileStore
	// changed, when set, publishes gitChangedEvent; the merge handler calls
	// it after a publish lands, since the timed pull will not see it.
	changed func(ctx context.Context)
}

func (s *server) read(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Path     string `json:"path"`
		Version  string `json:"version"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	var content []byte
	var err error
	if req.Version != "" {
		// A version read ignores worktree and path: it names content.
		content, err = s.repo.ReadVersion(req.Version)
	} else {
		content, err = s.repo.Read(req.Worktree, req.Path)
	}
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{
		"content_b64": base64.StdEncoding.EncodeToString(content),
		"version":     gitrepo.Version(content),
	})
}

func (s *server) ls(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Prefix   string `json:"prefix"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	res, err := s.repo.Ls(req.Worktree, req.Prefix)
	if err != nil {
		return nil, err
	}
	return jsonResp(res)
}

func (s *server) changes(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	res, err := s.repo.Changes(req.Worktree)
	if err != nil {
		return nil, err
	}
	return jsonResp(res)
}

func (s *server) write(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree    string  `json:"worktree"`
		Path        string  `json:"path"`
		ContentB64  *string `json:"content_b64"`
		FileID      *string `json:"file_id"`
		Message     string  `json:"message"`
		AuthorName  string  `json:"author_name"`
		AuthorEmail string  `json:"author_email"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if (req.ContentB64 == nil) == (req.FileID == nil) {
		return nil, fmt.Errorf("git: give exactly one of content_b64 or file_id")
	}
	var content []byte
	if req.FileID != nil {
		if s.files == nil {
			return nil, fmt.Errorf("git: file storage is not configured")
		}
		meta, err := s.files.meta(ctx, *req.FileID)
		if err != nil {
			return nil, err
		}
		if !meta.confirmed {
			return nil, fmt.Errorf("git: file %s is not confirmed", *req.FileID)
		}
		if meta.size > maxFileBytes {
			return nil, fmt.Errorf("git: file %s is %d bytes, over the %d byte limit", *req.FileID, meta.size, maxFileBytes)
		}
		if err := callerMayAccess(ctx, meta.groupID); err != nil {
			return nil, err
		}
		content, err = s.files.fetch(ctx, *req.FileID, meta.size)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		content, err = base64.StdEncoding.DecodeString(*req.ContentB64)
		if err != nil {
			return nil, err
		}
	}
	name, email := authorOverride(ctx, req.AuthorName, req.AuthorEmail)
	res, err := s.repo.Write(req.Worktree, req.Path, content, name, email, req.Message)
	if err != nil {
		return nil, err
	}
	return jsonResp(res)
}

// stat reports a path's presence, size and sha256 without sending its
// bytes: a missing file answers {exists: false}, a directory is an error.
func (s *server) stat(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, fmt.Errorf("git: path is required")
	}
	data, err := s.repo.Read(req.Worktree, req.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return jsonResp(map[string]any{"exists": false})
		}
		return nil, err
	}
	return jsonResp(map[string]any{
		"exists": true,
		"size":   len(data),
		"sha256": sha256Hex(data),
	})
}

// export copies a file's bytes into Files storage, content-addressed in
// the group's .git-export folder, and answers the Files row id.
func (s *server) export(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Path     string `json:"path"`
		GroupID  string `json:"group_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.GroupID == "" {
		return nil, fmt.Errorf("git: group_id is required")
	}
	if err := callerMayAccess(ctx, req.GroupID); err != nil {
		return nil, err
	}
	if s.files == nil {
		return nil, fmt.Errorf("git: file storage is not configured")
	}
	data, err := s.repo.Read(req.Worktree, req.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return jsonResp(map[string]any{"missing": true})
		}
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("git: %s is %d bytes, over the %d byte limit", req.Path, len(data), maxFileBytes)
	}
	ext := strings.ToLower(filepath.Ext(req.Path))
	id, err := s.files.export(ctx, req.GroupID, exportName(req.Path, data), mimeForExt(ext), data)
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{
		"file_id": id,
		"sha256":  sha256Hex(data),
		"size":    len(data),
	})
}

func (s *server) readdir(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	entries, err := s.repo.ReadDir(req.Worktree, req.Path)
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"entries": entries})
}

func (s *server) remove(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	name, email := authorFrom(ctx)
	if err := s.repo.Remove(req.Worktree, req.Path, name, email); err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"ok": true})
}

func (s *server) rename(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		OldPath  string `json:"oldPath"`
		NewPath  string `json:"newPath"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	name, email := authorFrom(ctx)
	if err := s.repo.Rename(req.Worktree, req.OldPath, req.NewPath, name, email); err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"ok": true})
}

func (s *server) list(ctx context.Context, body []byte) ([]byte, error) {
	wts, err := s.repo.Worktrees()
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"worktrees": wts})
}

func (s *server) create(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		From string `json:"from"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	wt, err := s.repo.CreateWorktree(req.From, req.Name)
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"worktree": wt})
}

func (s *server) del(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if err := s.repo.DeleteWorktree(req.Worktree); err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"ok": true})
}

func (s *server) merge(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree    string `json:"worktree"`
		DeleteAfter bool   `json:"delete_after"`
		AuthorName  string `json:"author_name"`
		AuthorEmail string `json:"author_email"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	name, email := authorOverride(ctx, req.AuthorName, req.AuthorEmail)
	res, err := s.repo.Merge(req.Worktree, req.DeleteAfter, name, email)
	if err != nil {
		return nil, err
	}
	// A publish advances the default branch locally and pushes it, so the
	// timed pull sees nothing new: announce it here, once, with the same
	// payload the pull path sends.
	if res.Merged && s.changed != nil {
		s.changed(ctx)
	}
	return jsonResp(res)
}

func (s *server) log(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Path     string `json:"path"`
		Limit    int    `json:"limit"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, fmt.Errorf("git: path is required")
	}
	entries, err := s.repo.Log(req.Worktree, req.Path, req.Limit)
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"history": entries})
}

func (s *server) show(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Sha      string `json:"sha"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Sha == "" || req.Path == "" {
		return nil, fmt.Errorf("git: sha and path are required")
	}
	diff, err := s.repo.Show(req.Worktree, req.Sha, req.Path)
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"diff": diff})
}

// authorOverride prefers an explicit author forwarded by a trusted calling
// plugin (the wiki forwards its end user so commits carry their authorship,
// not the wiki's), falling back to the request envelope identity.
//
// **invariant:** only server-side plugins can reach these handlers, so a
// forwarded author is as trustworthy as the calling plugin itself — never
// accept authorship from an end-user request body.
func authorOverride(ctx context.Context, name, email string) (string, string) {
	if strings.TrimSpace(name) != "" || strings.TrimSpace(email) != "" {
		return name, email
	}
	return authorFrom(ctx)
}

// authorFrom derives the commit author from the server-vouched
// identity. Falls back to empty (gitrepo defaults to a generic
// identity) when the request carried no envelope — e.g. a dev call
// with a shared key.
func authorFrom(ctx context.Context) (name, email string) {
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

// gitChangedEvent is the ephemeral event published when a pull advances the
// default branch. Subscribers refresh via events(types: ["git.changed"])
// instead of polling. Cross-plugin wire contract — keep in sync with the wiki
// plugin's subscriber.
const gitChangedEvent = "git.changed"

// pullLoop fast-forwards the repo from origin on a timer until ctx is
// cancelled, publishing gitChangedEvent whenever a pull advances the default
// branch so subscribers refresh on real changes rather than polling.
func pullLoop(ctx context.Context, p *plugin.Plugin, repo *gitrepo.Repo, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			changed, err := repo.Pull()
			if err != nil {
				log.Printf("git plugin: pull: %v", err)
				continue
			}
			if !changed {
				continue
			}
			publishChanged(ctx, p, repo)
		}
	}
}

// publishChanged publishes gitChangedEvent for repo's default branch. Both the
// pull loop and a landed publish use it, so the payload is identical.
func publishChanged(ctx context.Context, p *plugin.Plugin, repo *gitrepo.Repo) {
	if err := p.Publish(ctx, gitChangedEvent, map[string]any{"branch": repo.DefaultBranch()}); err != nil {
		log.Printf("git plugin: publish %s: %v", gitChangedEvent, err)
	}
}

func jsonResp(v any) ([]byte, error) { return json.Marshal(v) }
