package main

import (
	"cmp"
	"context"
	"encoding/json"
	"log"
	"slices"
	"sync"
	"time"

	"example.com/omni-plugin-git/gitrepo"
	"example.com/omni/plugin"
)

// lastPull is how a repository's latest pull went, the timed one or one asked for.
type lastPull struct {
	mu  sync.Mutex
	at  time.Time // zero: none since the plugin started
	err error
}

func (l *lastPull) note(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.at, l.err = time.Now(), err
}

func (l *lastPull) read() (time.Time, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.at, l.err
}

// repositoryStatus is one repository in git.status's answer.
type repositoryStatus struct {
	Repo string `json:"repo"` // its name in a call; "" is the first
	URL  string `json:"url"`  // without a password
	*gitrepo.Status
	PulledAt *time.Time `json:"pulled_at,omitempty"` // the last try since the plugin started
	Error    string     `json:"error,omitempty"`     // why it is not open, or the last pull failed
}

// status serves git.status: how every repository stands that the caller may use, by
// name. One that is not open is in the list, with the reason.
//
// With rows it answers them ready to show, for a page's list (status_rows.go).
func (rs *repositories) status(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Rows bool `json:"rows"`
		plugin.Window
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	out := []repositoryStatus{}
	for _, r := range rs.byName {
		ok, err := rs.allowed(ctx, r, "git.status")
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		st := repositoryStatus{Repo: r.Name, URL: gitrepo.RedactURL(r.URL)}
		s, err := r.server()
		if err == nil {
			var is gitrepo.Status
			if is, err = s.repo.Status(); err == nil {
				st.Status = &is
			}
			if at, perr := s.pulled.read(); !at.IsZero() {
				st.PulledAt = &at
				if err == nil {
					err = perr
				}
			}
		}
		if err != nil {
			st.Error = err.Error()
		}
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b repositoryStatus) int { return cmp.Compare(a.Repo, b.Repo) })
	if req.Rows {
		return jsonResp(statusRows(out, req.Window))
	}
	return jsonResp(map[string]any{"repositories": out})
}

// pull serves git.pull {repo?, reset?}: the timed pull now, and the drafts that
// origin has and this clone has not. With reset the default branch is put where
// origin's is even when origin's history was rewritten, which a pull refuses.
// Subscribers are told whatever came of it: who asks wants everybody to look again.
func (s *server) pull(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Reset bool `json:"reset"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	before, err := s.repo.Status()
	if err != nil {
		return nil, err
	}
	if req.Reset {
		err = s.repo.Follow()
	} else {
		_, err = s.repo.Pull()
	}
	s.pulled.note(err)
	if err != nil {
		return nil, err
	}
	if err := s.repo.Restore(); err != nil {
		return nil, err
	}
	after, err := s.repo.Status()
	if err != nil {
		return nil, err
	}
	if s.changed != nil {
		s.changed(ctx)
	}
	log.Printf("git plugin: pulled on request (reset: %v): %s is at %s", req.Reset, after.Branch, after.Commit)
	message := "There was nothing new."
	if before.Commit != after.Commit {
		message = "There is something new."
	}
	return jsonResp(map[string]any{"message": message, "changed": before.Commit != after.Commit, "commit": after.Commit, "drafts": after.Drafts})
}
