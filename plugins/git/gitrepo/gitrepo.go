// Package gitrepo is the git-operations layer behind the git plugin.
// It wraps the `git` CLI (via os/exec) rather than a pure-Go library
// because the plugin's model is built on real `git worktree`s — one
// checked-out directory per draft — which lets reads be a plain
// os.ReadFile and which the pure-Go libraries don't support well.
//
// **invariant:** the main worktree (mainDir) is only ever
// fast-forwarded from origin (or reset to origin's branch); the plugin never
// commits to it directly. Merge commits it makes are pushed at once, or undone.
// Edits go to draft worktrees, each on a branch under DraftPrefix, and only
// through Commit (Write, Remove and Rename are single-op Commits), which
// pushes each commit or rolls it back.
package gitrepo

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Config configures a Repo. URL + Dir are required.
type Config struct {
	// URL is the git remote the plugin clones and pulls from.
	URL string
	// Dir is the local root. The main checkout lives at Dir/main and
	// draft worktrees at Dir/worktrees/<id>.
	Dir string
	// DraftPrefix namespaces draft branches in origin so they're
	// distinguishable from branches created elsewhere. Default
	// "garnish-draft".
	DraftPrefix string
	// SSHCommand, when set, becomes core.sshCommand of the clone, which its
	// worktrees share, so that several repositories in one process each use
	// their own key. git itself prefers a GIT_SSH_COMMAND in the environment
	// over core.sshCommand, so an operator's own value always wins and the
	// plugin never reads or overwrites it.
	SSHCommand string
}

// Repo is a cloned git repository with a main worktree plus zero or
// more draft worktrees. All methods are safe for concurrent use; a
// single mutex serialises git operations (the working trees are shared
// state and git itself isn't reentrant on one repo).
type Repo struct {
	mainDir       string
	worktreeRoot  string
	draftPrefix   string
	defaultBranch string

	mu sync.Mutex

	// What git said about the drafts' commits, for the list of drafts: guarded by mu.
	changes kept[ChangesResult]
	ahead   kept[int]
	details kept[json.RawMessage] // nil where the file is not JSON
}

// Worktree describes one draft checkout.
type Worktree struct {
	ID     string `json:"id"`
	Branch string `json:"branch"`
	Path   string `json:"path"`
}

// WriteResult is returned from Write: the worktree the content landed
// in (possibly newly created), the resulting commit SHA, and the file's new
// version.
type WriteResult struct {
	Worktree string `json:"worktree"`
	Commit   string `json:"commit"`
	Version  string `json:"version"`
}

// MergeResult is returned from Merge. On success Merged is true and
// Commit holds the merge commit; on conflict Conflict is true and Files
// lists the conflicted paths (the merge is aborted, leaving main clean).
// A push failure is an error, never a MergeResult (main is reset to origin).
type MergeResult struct {
	Merged   bool     `json:"merged"`
	Commit   string   `json:"commit,omitempty"`
	Conflict bool     `json:"conflict,omitempty"`
	Files    []string `json:"files,omitempty"`
}

// Open clones the repo if Dir/main doesn't exist yet, then returns a
// ready Repo. Cloning is the slow path (network + checkout); callers
// should treat Open as the plugin's warm-up.
func Open(cfg Config) (*Repo, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("gitrepo: URL is required")
	}
	if cfg.Dir == "" {
		return nil, fmt.Errorf("gitrepo: Dir is required")
	}
	prefix := cfg.DraftPrefix
	if prefix == "" {
		prefix = "garnish-draft"
	}
	mainDir := filepath.Join(cfg.Dir, "main")
	r := &Repo{
		mainDir:      mainDir,
		worktreeRoot: filepath.Join(cfg.Dir, "worktrees"),
		draftPrefix:  prefix,
	}
	if _, err := os.Stat(filepath.Join(mainDir, ".git")); err != nil {
		if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
			return nil, fmt.Errorf("gitrepo: mkdir %s: %w", cfg.Dir, err)
		}
		if err := cloneMain(cfg.URL, mainDir, cfg.SSHCommand); err != nil {
			return nil, err
		}
	} else if err := useSSHCommand(mainDir, cfg.SSHCommand); err != nil {
		return nil, err
	} else if err := convertShallow(mainDir); err != nil {
		return nil, err
	}
	// Belt-and-suspenders for a pre-existing clone; worktrees inherit
	// this from the shared repo config.
	_, _ = run(mainDir, "config", "core.autocrlf", "false")
	branch, err := run(mainDir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("gitrepo: detect default branch: %w", err)
	}
	r.defaultBranch = strings.TrimSpace(branch)
	if err := os.MkdirAll(r.worktreeRoot, 0o755); err != nil {
		return nil, fmt.Errorf("gitrepo: mkdir worktrees: %w", err)
	}
	// Before anybody reads. A failure is not fatal either: a pull and a publish try again.
	if err := r.settleLocked(); err != nil {
		log.Printf("git plugin: %v", err)
	}
	// Bring every draft and details branch on origin back to disk. A failure
	// (origin unreachable, one bad draft) is logged, not fatal: the plugin
	// still serves what it has, and Restore can run again.
	if err := r.Restore(); err != nil {
		log.Printf("git plugin: restore: %v", err)
	}
	return r, nil
}

// cloneMain clones url into mainDir as a partial clone (--filter=blob:none):
// full commit and tree history, blobs fetched on demand. A remote that
// refuses the filter gets a plain full clone instead.
//
// core.autocrlf=false so checked-out bytes match the repo exactly — a
// content-serving plugin must not rewrite line endings. Set it during clone
// so the initial checkout obeys it.
//
// **Ensures:** on success mainDir is a complete (non-shallow) clone.
// **On error:** both clone attempts failed, or the first was stopped; mainDir is
// removed.
func cloneMain(url, mainDir, sshCommand string) error {
	args := []string{"-c", "core.autocrlf=false"}
	if sshCommand != "" {
		args = append(args, "-c", "core.sshCommand="+sshCommand)
	}
	args = append(args, url, mainDir)
	_, err := runFor(cloneLimit, "", append([]string{"clone", "--filter=blob:none"}, args...)...)
	if err == nil {
		return nil
	}
	_ = os.RemoveAll(mainDir)
	if errors.Is(err, errTooLong) || errors.Is(err, errStopped) { // a full clone takes longer still
		return fmt.Errorf("gitrepo: clone: %w", err)
	}
	if _, err := runFor(cloneLimit, "", append([]string{"clone"}, args...)...); err != nil {
		_ = os.RemoveAll(mainDir)
		return fmt.Errorf("gitrepo: clone: %w", err)
	}
	return nil
}

// useSSHCommand gives an existing clone the ssh command configured now, or
// takes an earlier one away.
func useSSHCommand(mainDir, sshCommand string) error {
	if sshCommand == "" {
		_, _ = run(mainDir, "config", "--unset-all", "core.sshCommand") // fails when there is none
		return nil
	}
	if _, err := run(mainDir, "config", "core.sshCommand", sshCommand); err != nil {
		return fmt.Errorf("gitrepo: set the ssh command: %w", err)
	}
	return nil
}

// convertShallow turns an existing --depth clone into a partial clone in
// place: it fetches the rest of the history without blobs (falling back to a
// plain unshallow when the remote refuses the filter). Worktrees share the
// object store and keep working. A clone that is not shallow is left alone,
// so this runs once.
//
// **On error:** the unshallow fetch failed; the clone is still the shallow
// one it was, and Open fails rather than serve without history.
func convertShallow(mainDir string) error {
	out, err := run(mainDir, "rev-parse", "--is-shallow-repository")
	if err != nil || strings.TrimSpace(out) != "true" {
		return nil
	}
	err = fetchFor(cloneLimit, mainDir, "--unshallow", "--filter=blob:none", "origin")
	if err != nil && !errors.Is(err, errTooLong) && !errors.Is(err, errStopped) {
		err = fetchFor(cloneLimit, mainDir, "--unshallow", "origin")
	}
	if err != nil {
		return fmt.Errorf("gitrepo: convert shallow clone: %w", err)
	}
	return nil
}

// DefaultBranch is the branch the main worktree tracks.
func (r *Repo) DefaultBranch() string { return r.defaultBranch }

// Pull fast-forwards the main worktree from origin and reports whether the
// default branch actually advanced. Assume many editors: this should run on a
// timer. A non-fast-forward (someone rewrote history on the default branch)
// returns an error rather than silently resetting. A merge that a publish left without
// pushing it is no such case: see settleLocked.
func (r *Repo) Pull() (changed bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.endMergeLocked(); err != nil {
		return false, err
	}
	before, _ := run(r.mainDir, "rev-parse", "HEAD")
	if err := r.settleLocked(); err != nil {
		return false, err
	}
	if err := fetch(r.mainDir, "origin"); err != nil {
		return false, fmt.Errorf("gitrepo: fetch: %w", err)
	}
	if _, err := run(r.mainDir, "merge", "--ff-only", "origin/"+r.defaultBranch); err != nil {
		return false, fmt.Errorf("gitrepo: ff main: %w", err)
	}
	after, _ := run(r.mainDir, "rev-parse", "HEAD")
	return strings.TrimSpace(before) != strings.TrimSpace(after), nil
}

// dirFor resolves a worktree id to its on-disk directory. Empty id or
// the default-branch name means the main worktree.
func (r *Repo) dirFor(worktree string) string {
	if worktree == "" || worktree == r.defaultBranch {
		return r.mainDir
	}
	return filepath.Join(r.worktreeRoot, worktree)
}

// run executes `git [-C dir] args...` and returns trimmed stdout. On a
// non-zero exit the error carries the combined output so callers can
// surface git's own message. As every git command here it has a limit.
func run(dir string, args ...string) (string, error) { return runFor(commandLimit, dir, args...) }

// runFor is run with another limit.
func runFor(limit timeLimit, dir string, args ...string) (string, error) {
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := gitCommand(limit, full...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s",
			strings.Join(redactArgs(args), " "), err, RedactURL(strings.TrimSpace(errb.String())))
	}
	return out.String(), nil
}

// runAuthored runs a git command with commit author identity injected
// via -c overrides, so commits carry the requesting user rather than
// the plugin's machine identity. Every merge that can make a commit goes
// through here, with git's guess of renamed folders off: when one side moves a
// file out of a folder and the other side moves one in, git takes the folder
// for renamed, puts files where nobody did, and can drop one while the merge
// succeeds. Single files that moved are still followed.
func runAuthored(dir, name, email string, args ...string) (string, error) {
	if name == "" {
		name = "garnish"
	}
	if email == "" {
		email = "garnish@localhost"
	}
	pre := []string{"-C", dir,
		"-c", "user.name=" + name,
		"-c", "user.email=" + email,
		"-c", "merge.directoryRenames=false"}
	cmd := gitCommand(commandLimit, append(pre, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s",
			strings.Join(redactArgs(args), " "), err, RedactURL(strings.TrimSpace(errb.String())))
	}
	return out.String(), nil
}

// sortedStrings returns a sorted copy — small helper for deterministic
// worktree listings.
func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// RedactURL removes a password from a URL's userinfo so a credentialed
// remote — https://user:token@host/… — cannot leak through logs or error
// messages. URLs without a password (git@host:repo, ssh://git@host/…,
// https://host/…) are returned unchanged. It scans for the first
// scheme://…@ occurrence, which covers a remote URL embedded anywhere in
// free-form git stderr.
func RedactURL(s string) string {
	i := strings.Index(s, "://")
	if i < 0 {
		return s // scp-style git@host:path, or not a URL
	}
	rest := s[i+3:]
	at := strings.IndexByte(rest, '@')
	if at < 0 {
		return s
	}
	userinfo := rest[:at]
	c := strings.IndexByte(userinfo, ':')
	if c < 0 {
		return s // userinfo is a bare username (e.g. ssh://git@host) — not a secret
	}
	return s[:i+3] + userinfo[:c] + ":***@" + rest[at+1:]
}

// redactArgs maps RedactURL over a command's args so a credentialed URL in
// the argv (notably the clone target) can't leak into an error. Non-URL
// args pass through untouched.
func redactArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = RedactURL(a)
	}
	return out
}
