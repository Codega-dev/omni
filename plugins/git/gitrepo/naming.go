package gitrepo

import (
	"fmt"
	"os"
	"strings"
)

// maxDraftID is the longest draft id Commit picks, suffix included.
const maxDraftID = 60

// maxDraftSuffix bounds the -N search for a free id. Reaching it means
// something is wrong (thousands of drafts with one name), not a busy repo.
const maxDraftSuffix = 1000

// slug lowercases s and reduces it to [a-z0-9-]: every run of anything else
// becomes one dash, and leading and trailing dashes are trimmed. Draft ids
// are branch names, not URLs, so Hugo's URLize is not needed here.
func slug(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// cutAtDash shortens a slug to at most n bytes without splitting a word: it
// cuts at the last dash that keeps the result within n. A slug whose first
// word alone is longer than n is cut hard at n.
//
// **Requires:** id is a slug (ASCII, so a byte cut never splits a rune).
// **Ensures:** len(result) <= n, and result has no leading or trailing dash.
func cutAtDash(id string, n int) string {
	if len(id) <= n {
		return id
	}
	if id[n] == '-' {
		return strings.Trim(id[:n], "-")
	}
	cut := id[:n]
	if i := strings.LastIndexByte(cut, '-'); i > 0 {
		cut = cut[:i]
	}
	return strings.Trim(cut, "-")
}

// subject returns the first line of a commit message.
func subject(message string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	return strings.TrimSpace(line)
}

// defaultDraftID is the id a new draft gets without a custom name:
// <user>-<slug of the message subject>, cut at a dash to maxDraftID. user is
// the slug of the author email's local part, else of the author name, else
// "anon". A subject with no letters or digits leaves just the user part.
func defaultDraftID(name, email, message string) string {
	user := ""
	if at := strings.IndexByte(email, '@'); at > 0 {
		user = slug(email[:at])
	}
	if user == "" {
		user = slug(name)
	}
	if user == "" {
		user = "anon"
	}
	id := user
	if s := slug(subject(message)); s != "" {
		id += "-" + s
	}
	return cutAtDash(id, maxDraftID)
}

// customDraftID is the id for a caller-chosen draft name: its slug, with no
// user prefix, cut at a dash to maxDraftID.
func customDraftID(draftName string) string {
	return cutAtDash(slug(draftName), maxDraftID)
}

// checkDraftID refuses an id that is empty or that would read as the default
// branch: main, master, HEAD or the repo's own default branch name.
//
// **On error:** the id is unusable; the caller writes nothing.
func (r *Repo) checkDraftID(id string) error {
	switch id {
	case "":
		return fmt.Errorf("gitrepo: the draft name has no letters or digits")
	case "main", "master", "head", slug(r.defaultBranch):
		return fmt.Errorf("gitrepo: %q is reserved and cannot name a draft", id)
	}
	return nil
}

// pickDraftIDLocked returns base, or base-2, base-3 and so on: the first id
// no local worktree, local branch or origin branch in the draft namespace
// uses. A taken id is never reused, so two drafts with one message never
// share a branch. The caller holds r.mu, so two concurrent first saves see
// each other's draft.
//
// **Requires:** base passed checkDraftID.
// **Ensures:** the returned id is at most maxDraftID bytes and free.
// **On error:** origin could not be listed (the id would be a guess), or no
// free suffix was found below maxDraftSuffix.
func (r *Repo) pickDraftIDLocked(base string) (string, error) {
	taken, err := r.takenDraftIDsLocked()
	if err != nil {
		return "", err
	}
	for n := 1; n < maxDraftSuffix; n++ {
		cand := base
		if n > 1 {
			suffix := fmt.Sprintf("-%d", n)
			cand = cutAtDash(base, maxDraftID-len(suffix)) + suffix
		}
		if taken[cand] {
			continue
		}
		if _, err := os.Lstat(r.dirFor(cand)); err == nil {
			continue
		}
		return cand, nil
	}
	return "", fmt.Errorf("gitrepo: no free draft name for %q", base)
}

// takenDraftIDsLocked collects the draft ids in use: local branches and
// remote-tracking refs under the draft prefix, worktree directories, and the
// draft branches origin has now (ls-remote, so a draft another clone pushed
// counts without fetching its objects). The caller holds r.mu.
//
// **On error:** listing origin failed; the set would be incomplete.
func (r *Repo) takenDraftIDsLocked() (map[string]bool, error) {
	taken := map[string]bool{}
	pre := r.draftPrefix + "/"
	mpre := r.draftPrefix + "-meta/"
	refs, err := run(r.mainDir, "for-each-ref", "--format=%(refname)",
		"refs/heads/"+pre, "refs/remotes/origin/"+pre, "refs/heads/"+mpre, "refs/remotes/origin/"+mpre)
	if err != nil {
		return nil, err
	}
	for _, ref := range splitLines(refs) {
		ref = strings.TrimPrefix(ref, "refs/heads/")
		ref = strings.TrimPrefix(ref, "refs/remotes/origin/")
		taken[strings.TrimPrefix(strings.TrimPrefix(ref, pre), mpre)] = true
	}
	if entries, err := os.ReadDir(r.worktreeRoot); err == nil {
		for _, e := range entries {
			taken[e.Name()] = true
		}
	}
	remote, err := run(r.mainDir, "ls-remote", "--heads", "origin")
	if err != nil {
		return nil, fmt.Errorf("gitrepo: list origin drafts: %w", err)
	}
	for _, line := range splitLines(remote) {
		_, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if id, ok := strings.CutPrefix(ref, "refs/heads/"+pre); ok {
			taken[id] = true
		}
		if id, ok := strings.CutPrefix(ref, "refs/heads/"+mpre); ok {
			taken[id] = true
		}
	}
	return taken, nil
}
