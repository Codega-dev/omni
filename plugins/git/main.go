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
// Every handler but git.views.describe takes { repo? }, the name of one of
// GIT_REPOSITORIES; without it the call is about GIT_REPO_URL's (repos.go).
//
// Handlers:
//
//	git.read              { worktree?, path?, version? }      -> { content_b64, version }
//	git.read_many         { versions: [id] }                  -> { files: {version: content_b64}, rest: [id], too_large: [{version, size}] }
//	git.ls                { worktree?, prefix? }              -> { head, files: [{path, version, size}] }
//	git.changes           { worktree }                        -> { head, trunk, base, files: [{path, status, version, old_version}] }
//	git.commit            { worktree?, from?, expect_head?, merge_trunk?, allow_empty?, draft_name?, message, ops, author_name?, author_email? }
//	                      -> { status: "committed"|"stale"|"moved", ... } (see gitrepo.CommitResult)
//	git.write             { worktree?, path, content_b64 | file_id, sha256?, message, author_name?, author_email? } -> { worktree, commit, version }
//	git.stat              { worktree?, path }                 -> { exists, size, sha256 }
//	git.export            { worktree?, path, group_id }       -> { file_id, sha256, size } | { missing: true }
//	git.remove            { worktree, path }                  -> { ok }
//	git.rename            { worktree, oldPath, newPath }      -> { ok }
//	git.drafts.list       {}                                  -> { drafts: [{ id, branch, head, updated, ahead, pushed, meta_version, details? }] }
//	git.drafts.meta.read  { worktree, names?, prefix? }       -> { version, files: { name: content_b64 } }
//	git.drafts.meta.write { worktree, base?, ops: [{op, name, content_b64?}], author_name?, author_email? } -> { status: "written"|"stale", version }
//	git.worktrees.list    {}                                  -> { worktrees: [...] }
//	git.worktrees.create  { from?, name }                     -> { worktree }
//	git.worktrees.delete  { worktree, expect_head? }          -> { ok }, or with expect_head { ok, status: "deleted" } | { status: "moved", head }
//	git.worktrees.merge   { worktree, delete_after?, author_name?, author_email? } -> MergeResult
//	git.publish           { worktree, expect_head, expect_trunk?, message?, delete_after? (default true), author_name?, author_email? }
//	                      -> { status: "published"|"moved"|"trunk_moved"|"conflict", ... } (see gitrepo.PublishResult)
//	git.log               { worktree?, path, limit?, versions? } -> { history: [{sha, date, message, author, version}] }; with versions: true
//	                      what the branch itself got, a merge as one: each also { authors, before, diff }
//	git.times             { worktree? }                 -> { head, files: {path: date} }
//	git.show              { worktree?, sha, path }      -> { diff }
//	git.contains          { commit }                          -> { status: "contained"|"not_contained"|"unknown", trunk }
//
// git.commit applies several writes and removes as one commit and one push
// under the repo lock, refusing the whole commit with status "stale" if any
// op's base version changed, or "moved" if expect_head no longer holds.
// git.write, git.remove and git.rename are single-op commits on the same
// path, so they push too. Committing with no worktree branches off the
// default branch and returns the new draft id (<user>-<slug of the message
// subject>, then -2, -3 when taken, or draft_name's slug). A merge conflict
// returns the conflicted files. git.publish is the guarded form: it merges
// only if the draft is still at expect_head (else "moved") and trunk is still
// at expect_trunk when given (else "trunk_moved"), answers a conflict with
// base, trunk and draft versions per file, and on landing deletes the draft
// and its details. A landed publish or merge also publishes git.changed
// { branch, repo? }, once.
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
	_ "embed"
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
	_ "time/tzdata" // plugin.Window.Time, on a host without zones

	"example.com/omni-plugin-git/gitrepo"
	"example.com/omni/plugin"
)

// The plugin's manifest, built in because its package installs the program alone:
// what it asks to be granted, and the roles a tenant gets.
var (
	//go:embed permissions.txt
	permissionsTxt []byte
	//go:embed roles.txt
	rolesTxt []byte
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
	// Announced at registration and recorded on the Plugins row: permissions.txt
	// is what this plugin needs beyond its own fragment tables, granted when an
	// operator approves the AccessRequests ticket the server files for it.
	// roles.txt holds the tenant roles, instantiated per group when the operator
	// enables the module for it; never at root.
	if err := p.AnnounceManifest(permissionsTxt, rolesTxt); err != nil {
		log.Fatalf("git plugin: %v", err)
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
	gitrepo.SetLimits(cfg.CommandTimeout, cfg.CloneTimeout)
	files := pluginFileStore{p: p}
	repos := newRepositories(cfg, p.Client.CallerMayInvoke)
	// The first repository is the plugin's reason to run: without it a restart
	// tries again, where the unit's failures are seen.
	first := repos.byName[""]
	if err := first.open(cfg.DraftPrefix, files, first.announce(p)); err != nil {
		log.Fatalf("git plugin: open repo: %v", err)
	}
	handle := func(name string, fn handler) { p.Handle(name, repos.handle(name, fn)) }
	handle("git.read", (*server).read)
	handle("git.read_many", (*server).readMany)
	handle("git.readdir", (*server).readdir)
	handle("git.ls", (*server).ls)
	handle("git.changes", (*server).changes)
	handle("git.commit", (*server).commit)
	handle("git.drafts.list", (*server).draftsList)
	handle("git.drafts.meta.read", (*server).metaRead)
	handle("git.drafts.meta.write", (*server).metaWrite)
	handle("git.write", (*server).write)
	handle("git.remove", (*server).remove)
	handle("git.rename", (*server).rename)
	handle("git.worktrees.list", (*server).list)
	handle("git.worktrees.create", (*server).create)
	handle("git.worktrees.delete", (*server).del)
	handle("git.worktrees.merge", (*server).merge)
	handle("git.publish", (*server).publish)
	handle("git.log", (*server).log)
	handle("git.times", (*server).times)
	handle("git.show", (*server).show)
	handle("git.contains", (*server).contains)
	handle("git.stat", (*server).stat)
	handle("git.export", (*server).export)
	handle("git.pull", (*server).pull)
	p.Handle("git.status", repos.status) // of every repository, so it asks for each itself
	p.Handle("git.views.describe", serveGitViews)

	// Periodic fast-forward pull — assume many editors upstream. Publishes
	// gitChangedEvent on every pull that advances the branch so subscribers
	// (e.g. the wiki plugin) refresh on real changes without polling.
	for _, r := range repos.byName {
		if r == first {
			go pullLoop(ctx, first.srv, pullInterval(cfg))
			continue
		}
		go r.keepOpening(ctx, func() error { return r.open(cfg.DraftPrefix, files, r.announce(p)) }, func(s *server) {
			s.changed(ctx) // whoever asked before it was open asks again
			pullLoop(ctx, s, pullInterval(cfg))
		})
	}

	// Sweep expired exports: one sweep at startup, then every hour until
	// the plugin's context ends. Runs in its own goroutine so startup is
	// never blocked on Files storage.
	go func() {
		for {
			n, err := sweepExports(ctx, files, time.Now())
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
	pulled  lastPull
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

// readMany serves git.read_many: many blobs by version in one answer (see
// gitrepo.ReadMany, whose limits keep it under the channel's message cap).
//
// **Requires:** body is {"versions": [blob id, ...]}.
// **Ensures:** content is base64; files, rest and too_large are never null.
// **On error:** malformed JSON or anything ReadMany refuses.
func (s *server) readMany(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	res, err := s.repo.ReadMany(req.Versions)
	if err != nil {
		return nil, err
	}
	return jsonResp(res)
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

// commitRequest is git.commit's wire request. Base is a pointer so an absent
// base (unchecked) differs from "" (the file must not exist).
type commitRequest struct {
	Worktree    string `json:"worktree"`
	From        string `json:"from"`
	ExpectHead  string `json:"expect_head"`
	MergeTrunk  string `json:"merge_trunk"`
	AllowEmpty  bool   `json:"allow_empty"`
	DraftName   string `json:"draft_name"`
	Message     string `json:"message"`
	AuthorName  string `json:"author_name"`
	AuthorEmail string `json:"author_email"`
	Ops         []struct {
		Op         string  `json:"op"`
		Path       string  `json:"path"`
		ContentB64 *string `json:"content_b64"`
		Base       *string `json:"base"`
		From       string  `json:"from"`
		To         string  `json:"to"`
	} `json:"ops"`
	Meta []metaOpWire `json:"meta"`
}

// metaOpWire is one details op on the wire (git.commit's meta and
// git.drafts.meta.write's ops). ContentB64 is required for put and append.
type metaOpWire struct {
	Op         string  `json:"op"`
	Name       string  `json:"name"`
	ContentB64 *string `json:"content_b64"`
}

// metaOps decodes wire details ops.
//
// **On error:** a put or append without content_b64, or invalid base64.
func metaOps(in []metaOpWire) ([]gitrepo.MetaOp, error) {
	out := make([]gitrepo.MetaOp, 0, len(in))
	for i, o := range in {
		op := gitrepo.MetaOp{Op: o.Op, Name: o.Name}
		if o.Op == gitrepo.MetaPut || o.Op == gitrepo.MetaAppend {
			if o.ContentB64 == nil {
				return nil, fmt.Errorf("git: details op %d (%s %s) needs content_b64", i, o.Op, o.Name)
			}
			b, err := base64.StdEncoding.DecodeString(*o.ContentB64)
			if err != nil {
				return nil, fmt.Errorf("git: details op %d (%s %s): %w", i, o.Op, o.Name, err)
			}
			op.Content = b
		}
		out = append(out, op)
	}
	return out, nil
}

// draftsList serves git.drafts.list: every draft with its details.
func (s *server) draftsList(_ context.Context, _ []byte) ([]byte, error) {
	drafts, err := s.repo.Drafts()
	if err != nil {
		return nil, err
	}
	return jsonResp(map[string]any{"drafts": drafts})
}

// metaRead serves git.drafts.meta.read. names and prefix narrow the files
// returned (see gitrepo.MetaFilter); with neither, every file is returned.
func (s *server) metaRead(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string   `json:"worktree"`
		Names    []string `json:"names"`
		Prefix   string   `json:"prefix"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	st, err := s.repo.ReadMetaFiltered(req.Worktree, gitrepo.MetaFilter{Names: req.Names, Prefix: req.Prefix})
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for name, b := range st.Files {
		files[name] = base64.StdEncoding.EncodeToString(b)
	}
	return jsonResp(map[string]any{"version": st.Version, "files": files})
}

// metaWrite serves git.drafts.meta.write. A stale base is an answer, not an
// error.
func (s *server) metaWrite(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string       `json:"worktree"`
		Base     *string      `json:"base"`
		Ops      []metaOpWire `json:"ops"`
		// The author a trusted calling plugin forwards; see authorOverride.
		AuthorName  string `json:"author_name"`
		AuthorEmail string `json:"author_email"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	ops, err := metaOps(req.Ops)
	if err != nil {
		return nil, err
	}
	name, email := authorOverride(ctx, req.AuthorName, req.AuthorEmail)
	res, err := s.repo.WriteMeta(req.Worktree, req.Base, ops, name, email)
	if err != nil {
		return nil, err
	}
	return jsonResp(res)
}

// commit serves git.commit: several ops, one commit, one push (see
// gitrepo.Repo.Commit). Stale and moved are answers, not errors, because a
// plugin error can't carry the stale list.
//
// **On a rename op:** CodedError UNSUPPORTED; nothing is written.
// **Meta:** for a new draft only; the draft's first details record (creator
// and created time) is always written, with these ops added.
// **On error:** a malformed request or any failure Commit reports.
func (s *server) commit(ctx context.Context, body []byte) ([]byte, error) {
	var req commitRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	meta, err := metaOps(req.Meta)
	if err != nil {
		return nil, err
	}
	ops := make([]gitrepo.CommitOp, 0, len(req.Ops))
	for i, o := range req.Ops {
		op := gitrepo.CommitOp{Op: o.Op, Path: o.Path, Base: o.Base, From: o.From, To: o.To}
		if o.Op == gitrepo.OpWrite {
			if o.ContentB64 == nil {
				return nil, fmt.Errorf("git.commit: op %d (write %s) needs content_b64", i, o.Path)
			}
			b, err := base64.StdEncoding.DecodeString(*o.ContentB64)
			if err != nil {
				return nil, fmt.Errorf("git.commit: op %d (write %s): %w", i, o.Path, err)
			}
			op.Content = b
		}
		ops = append(ops, op)
	}
	name, email := authorOverride(ctx, req.AuthorName, req.AuthorEmail)
	res, err := s.repo.Commit(gitrepo.CommitRequest{
		Worktree: req.Worktree, From: req.From, ExpectHead: req.ExpectHead,
		MergeTrunk: req.MergeTrunk, AllowEmpty: req.AllowEmpty, DraftName: req.DraftName, Message: req.Message,
		AuthorName: name, AuthorEmail: email, Ops: ops, Meta: meta,
	})
	if errors.Is(err, gitrepo.ErrRenameUnsupported) {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "%s", gitrepo.ErrRenameUnsupported.Error())
	}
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
		SHA256      string  `json:"sha256"`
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
	if req.SHA256 != "" && req.FileID == nil {
		return nil, fmt.Errorf("git: sha256 goes with file_id")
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
		if req.SHA256 != "" && sha256Hex(content) != req.SHA256 {
			return nil, plugin.Refusef(plugin.CodeNotAllowed, "git: the bytes of file %s are not the ones asked for; they changed since they were looked at", *req.FileID)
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

// del serves git.worktrees.delete. With expect_head it deletes only a draft
// still at that commit; moved is an answer, not an error, as in git.publish.
//
// **Ensures:** without expect_head the draft is deleted whatever it holds and
// the answer is {ok} alone, as before the field existed.
// **On error:** a malformed request, an expect_head sent empty (a caller that
// meant to be guarded must not delete unguarded), or a failed delete.
func (s *server) del(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree   string  `json:"worktree"`
		ExpectHead *string `json:"expect_head"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.ExpectHead != nil {
		if *req.ExpectHead == "" {
			return nil, errors.New("git.worktrees.delete: expect_head is empty; leave it out to delete without a check")
		}
		res, err := s.repo.DeleteWorktreeAt(req.Worktree, *req.ExpectHead)
		if err != nil {
			return nil, err
		}
		if res.Status == gitrepo.DeleteDeleted {
			return jsonResp(map[string]any{"ok": true, "status": res.Status})
		}
		return jsonResp(res)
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

// publish serves git.publish: Repo.Publish, then git.changed once if it landed.
// moved, trunk_moved and conflict are answers, not errors.
//
// **Requires:** worktree and expect_head.
// **Ensures:** git.changed fires only for status "published".
// **On error:** a malformed request, a missing expect_head, an unknown draft,
// or a push failure (main reset, draft kept).
func (s *server) publish(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree    string `json:"worktree"`
		ExpectHead  string `json:"expect_head"`
		ExpectTrunk string `json:"expect_trunk"`
		Message     string `json:"message"`
		DeleteAfter *bool  `json:"delete_after"`
		AuthorName  string `json:"author_name"`
		AuthorEmail string `json:"author_email"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Worktree == "" || req.ExpectHead == "" {
		return nil, errors.New("git.publish: worktree and expect_head are required")
	}
	name, email := authorOverride(ctx, req.AuthorName, req.AuthorEmail)
	res, err := s.repo.Publish(gitrepo.PublishRequest{
		Worktree: req.Worktree, ExpectHead: req.ExpectHead, ExpectTrunk: req.ExpectTrunk,
		Message: req.Message, DeleteAfter: req.DeleteAfter == nil || *req.DeleteAfter,
		AuthorName: name, AuthorEmail: email,
	})
	if err != nil {
		return nil, err
	}
	if res.Status == gitrepo.PublishPublished && s.changed != nil {
		s.changed(ctx)
	}
	return jsonResp(res)
}

func (s *server) log(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
		Path     string `json:"path"`
		Limit    int    `json:"limit"`
		Versions bool   `json:"versions"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, fmt.Errorf("git: path is required")
	}
	if req.Versions {
		list, err := s.repo.Versions(req.Worktree, req.Path, req.Limit)
		if err != nil {
			return nil, err
		}
		return jsonResp(map[string]any{"history": list})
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

// contains serves git.contains: whether a commit is in the default branch's
// history (see gitrepo.Contains). An unknown commit is an answer, not an error.
//
// **On error:** a malformed request or id, or origin could not be asked.
func (s *server) contains(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	res, err := s.repo.Contains(req.Commit)
	if err != nil {
		return nil, err
	}
	return jsonResp(res)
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

// pullLoop fast-forwards s's repository from origin on a timer until ctx is
// cancelled, publishing gitChangedEvent whenever a pull advances the default
// branch so subscribers refresh on real changes rather than polling.
func pullLoop(ctx context.Context, s *server, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			changed, err := s.repo.Pull()
			s.pulled.note(err)
			if err != nil {
				log.Printf("git plugin: pull: %v", err)
				continue
			}
			if !changed {
				continue
			}
			s.changed(ctx)
		}
	}
}

// announce publishes gitChangedEvent for r's default branch. Both the pull loop
// and a landed publish use it, so the payload is identical.
func (r *served) announce(p *plugin.Plugin) func(ctx context.Context, repo *gitrepo.Repo) {
	return func(ctx context.Context, repo *gitrepo.Repo) {
		payload := map[string]any{"branch": repo.DefaultBranch()}
		if r.Name != "" {
			payload["repo"] = r.Name
		}
		if err := p.Publish(ctx, gitChangedEvent, payload); err != nil {
			log.Printf("git plugin: publish %s: %v", gitChangedEvent, err)
		}
	}
}

func jsonResp(v any) ([]byte, error) { return json.Marshal(v) }
