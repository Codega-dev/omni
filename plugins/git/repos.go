package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"example.com/omni-plugin-git/gitrepo"
	"example.com/omni/plugin"
)

// Repository is one git remote the plugin serves. GIT_REPO_URL is the first,
// whose Name is ""; GIT_REPOSITORIES lists the others.
type Repository struct {
	// Name is the "repo" of a call.
	Name string `json:"name"`
	URL  string `json:"url"`
	// SSHKey is the private-key file; "" is the first repository's.
	SSHKey string `json:"ssh_key"`
	// GroupID is the group whose git roles reach this repository. A repository
	// without one answers other plugins only.
	GroupID string `json:"group_id"`
}

// repoNameRE is what a name may be: it is part of addresses and of a folder.
var repoNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// parseRepositories reads GIT_REPOSITORIES, a JSON list on one line.
//
// **Ensures:** every name is usable and there once, every url is there, and a
// missing ssh_key is sshKey.
// **On a list that says anything it does not know:** an error, so a typing
// mistake never leaves a repository open to the wrong people.
func parseRepositories(list, sshKey string) ([]Repository, error) {
	if list == "" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(list)))
	dec.DisallowUnknownFields()
	var repos []Repository
	if err := dec.Decode(&repos); err != nil {
		return nil, fmt.Errorf("not a JSON list of repositories: %w", err)
	}
	if dec.More() {
		return nil, errors.New("there is text after the list")
	}
	seen := map[string]bool{}
	for i := range repos {
		r := &repos[i]
		switch {
		case !repoNameRE.MatchString(r.Name):
			return nil, fmt.Errorf("%q is not a name: use lower-case letters, digits and hyphens, at most 40", r.Name)
		case seen[r.Name]:
			return nil, fmt.Errorf("%q is there twice", r.Name)
		case r.URL == "":
			return nil, fmt.Errorf("%q has no url", r.Name)
		}
		seen[r.Name] = true
		if r.SSHKey == "" {
			r.SSHKey = sshKey
		}
	}
	return repos, nil
}

// served is one repository and what answers for it.
type served struct {
	Repository
	dir string

	mu  sync.Mutex
	srv *server // nil until the repository is open
	err error   // why it is not
}

func (r *served) server() (*server, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.srv == nil {
		return nil, fmt.Errorf("git: the repository %q is not ready: %w", r.Name, r.err)
	}
	return r.srv, nil
}

// repositories are what the plugin serves, by name.
//
// **invariant:** every handler that reads or changes a repository is registered
// through handle, the one place that finds the repository of a call and decides
// whether the caller may use it.
type repositories struct {
	byName map[string]*served
	// mayInvoke asks omni whether the caller's grant reaches a group; main sets
	// Client.CallerMayInvoke.
	mayInvoke func(ctx context.Context, handler, groupID string) (bool, error)
}

// newRepositories lists the first repository and the others of cfg, none open.
func newRepositories(cfg Config, mayInvoke func(ctx context.Context, handler, groupID string) (bool, error)) *repositories {
	rs := &repositories{byName: map[string]*served{}, mayInvoke: mayInvoke}
	first := Repository{URL: cfg.RepoURL, SSHKey: cfg.SSHKey, GroupID: cfg.GroupID}
	rs.byName[""] = &served{Repository: first, dir: cfg.RepoDir, err: errOpening}
	for _, r := range cfg.Repositories {
		rs.byName[r.Name] = &served{Repository: r, dir: filepath.Join(cfg.RepoDir, "repositories", r.Name), err: errOpening}
	}
	return rs
}

var errOpening = errors.New("it is being opened")

// handler is one of server's handlers, before it is known for which repository.
type handler func(s *server, ctx context.Context, body []byte) ([]byte, error)

// handle is fn for the repository a call names with "repo"; "" is the first.
//
// **Ensures:** with one repository that names no group nothing is asked, as the
// grant to invoke the handler is the whole question then. Otherwise a person's
// grant has to reach the repository's group, and a repository without a group
// answers plugins only: a role somebody holds for another repository would open it.
// **On a repository that does not exist or that the caller may not use:** the same
// NOT_FOUND, which does not tell the two apart.
func (rs *repositories) handle(name string, fn handler) plugin.HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var req struct {
			Repo string `json:"repo"`
		}
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, err
			}
		}
		r := rs.byName[req.Repo]
		if r == nil {
			return nil, noRepository(req.Repo)
		}
		if ok, err := rs.allowed(ctx, r, name); err != nil {
			return nil, fmt.Errorf("git: ask whether the caller may use the repository: %w", err)
		} else if !ok {
			return nil, noRepository(req.Repo)
		}
		s, err := r.server()
		if err != nil {
			return nil, err
		}
		return fn(s, ctx, body)
	}
}

func (rs *repositories) allowed(ctx context.Context, r *served, handler string) (bool, error) {
	if r.GroupID == "" && len(rs.byName) == 1 {
		return true, nil
	}
	if id, ok := plugin.IdentityFromContext(ctx); ok && (id.Kind == "plugin" || id.Kind == plugin.KindServer) {
		return true, nil
	}
	if r.GroupID == "" {
		return false, nil
	}
	return rs.mayInvoke(ctx, handler, r.GroupID)
}

func noRepository(name string) error {
	return plugin.Refusef(plugin.CodeNotFound, "git: there is no repository %q", name)
}

// sshCommandFor drives git's ssh transport with the private key in the file key,
// "" with whatever ssh finds itself. The host key is trusted on first use.
func sshCommandFor(key string) string {
	if key == "" {
		return ""
	}
	return "ssh -i " + key + " -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new"
}

// open clones or opens r and starts answering for it.
func (r *served) open(draftPrefix string, files fileStore, changed func(ctx context.Context, repo *gitrepo.Repo)) error {
	log.Printf("git plugin: cloning/opening %s under %s ...", gitrepo.RedactURL(r.URL), r.dir)
	repo, err := gitrepo.Open(gitrepo.Config{URL: r.URL, Dir: r.dir, DraftPrefix: draftPrefix, SSHCommand: sshCommandFor(r.SSHKey)})
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.err = err
		return err
	}
	log.Printf("git plugin: %s is ready on branch %q", gitrepo.RedactURL(r.URL), repo.DefaultBranch())
	r.srv = &server{repo: repo, files: files, changed: func(ctx context.Context) { changed(ctx, repo) }}
	return nil
}

// openRetry is how long after a failed try a repository of GIT_REPOSITORIES is
// opened again. It doubles up to a minute. A variable for tests.
var openRetry = 2 * time.Second

// keepOpening tries r until it is open or ctx ends, so a repository that cannot be
// reached stops nobody from using the others. ready runs once it is open.
func (r *served) keepOpening(ctx context.Context, try func() error, ready func(*server)) {
	for wait := openRetry; ; wait = min(2*wait, time.Minute) {
		err := try()
		if err == nil {
			break
		}
		log.Printf("git plugin: open the repository %q: %v — trying again", r.Name, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	if s, err := r.server(); err == nil {
		ready(s)
	}
}
