package gitrepo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Details-branch op kinds.
const (
	MetaPut    = "put"
	MetaAppend = "append"
	MetaDelete = "delete"
)

// StatusWritten is the answer to a details write that landed.
const StatusWritten = "written"

// draftFile is the details file Commit writes for every new draft.
const draftFile = "draft.json"

// maxMetaName is the longest details file name, in bytes.
const maxMetaName = 1024

// MetaOp is one change to a draft's details files.
type MetaOp struct {
	// Op is MetaPut, MetaAppend or MetaDelete.
	Op string
	// Name is a file name relative to the details tree, with forward
	// slashes ("draft.json", "review/a.json"), as checkMetaName accepts it.
	// A delete of a folder name removes everything under it.
	Name string
	// Content is the bytes a put stores or an append adds to the end.
	Content []byte
}

// MetaState is a draft's details as last committed.
type MetaState struct {
	// Version is the details branch's commit, "" when the draft has none.
	Version string
	// Files maps each file name to its bytes.
	Files map[string][]byte
}

// MetaFilter picks the details files a read returns: those listed in Names
// together with those whose name starts with Prefix. The zero value picks
// every file. A non-nil empty Names is a filter that lists nothing.
type MetaFilter struct {
	Names  []string
	Prefix string
}

// MetaWriteResult is WriteMeta's answer. Status is StatusWritten, or
// StatusStale with Version set to the branch's actual commit (nothing was
// written).
type MetaWriteResult struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// metaBranch is the branch holding draft id's details.
func (r *Repo) metaBranch(id string) string { return r.draftPrefix + "-meta/" + id }

// draftDetails is the content of a new draft's first draft.json.
type draftDetails struct {
	Schema   int    `json:"schema"`
	ID       string `json:"id"`
	Creator  string `json:"creator"`
	Created  string `json:"created"`
	Assignee string `json:"assignee"`
	Name     string `json:"name"`
}

// ReadMeta returns all of a draft's details files.
//
// **Requires:** id names an existing draft.
// **Ensures:** a draft with no details branch yields Version "" and no files.
// **On error:** an unknown draft or a git failure.
func (r *Repo) ReadMeta(id string) (MetaState, error) {
	return r.ReadMetaFiltered(id, MetaFilter{})
}

// ReadMetaFiltered returns the details files filter picks.
//
// **Requires:** id names an existing draft; every filter name passes
// checkMetaName.
// **Ensures:** Version is the details branch's commit whatever the filter
// picks; a picked name that does not exist is absent from Files; only the
// blobs of returned files are read. A draft with no details branch yields
// Version "" and no files.
// **On error:** an invalid filter name, an unknown draft or a git failure.
func (r *Repo) ReadMetaFiltered(id string, filter MetaFilter) (MetaState, error) {
	wanted := make(map[string]bool, len(filter.Names))
	for _, name := range filter.Names {
		if err := checkMetaName(name); err != nil {
			return MetaState{}, err
		}
		wanted[name] = true
	}
	all := filter.Names == nil && filter.Prefix == ""

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.draftDirLocked(id); err != nil {
		return MetaState{}, err
	}
	head, err := r.refShaLocked("refs/heads/" + r.metaBranch(id))
	if err != nil {
		return MetaState{}, err
	}
	st := MetaState{Version: head, Files: map[string][]byte{}}
	if head == "" {
		return st, nil
	}
	blobs, err := r.metaTreeLocked(head)
	if err != nil {
		return MetaState{}, err
	}
	for name, blob := range blobs {
		if !all && !wanted[name] && (filter.Prefix == "" || !strings.HasPrefix(name, filter.Prefix)) {
			continue
		}
		b, err := run(r.mainDir, "cat-file", "blob", blob)
		if err != nil {
			return MetaState{}, err
		}
		st.Files[name] = []byte(b)
	}
	return st, nil
}

// checkMetaName reports whether name is a valid details file name. Names are
// never rewritten: what is accepted is stored exactly as given.
//
// **Ensures:** a nil answer means name is valid UTF-8 of 1 to maxMetaName
// bytes, a relative forward-slash path with no empty, "." or ".." segment
// (so no leading, trailing or doubled slash), no segment equal to ".git" in
// any case, no backslash and no control character.
// **On error:** name breaks one of those rules.
func checkMetaName(name string) error {
	if name == "" || len(name) > maxMetaName {
		return fmt.Errorf("gitrepo: invalid details name %.80q: must be 1 to %d bytes", name, maxMetaName)
	}
	if !utf8.ValidString(name) || strings.ContainsRune(name, '\\') || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("gitrepo: invalid details name %q: not UTF-8, or holds a backslash or control character", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return fmt.Errorf("gitrepo: invalid details name %q: segment %q is not allowed", name, part)
		}
	}
	return nil
}

// WriteMeta applies ops, in order, to a draft's details as one commit on its
// details branch, and pushes it. The branch is created (an orphan with no
// history shared with trunk) on the first write.
//
// **invariant:** the details branch is never checked out and never merged:
// every change is made with plumbing, so it needs no worktree, and publish
// merges only the draft's own branch.
// **invariant:** the branch's history is linear, and origin never holds a
// details commit the local branch lacks because of WriteMeta.
//
// **Requires:** id names an existing draft; at least one op; every op name
// passes checkMetaName; after the last op no name is both a file and a
// folder.
// **Ensures:** on StatusWritten the commit is on origin. An append is made
// under the repo lock, so concurrent appends all survive without a base.
// **On stale base:** base (the version the caller read, "" = no branch yet)
// differs from the branch's commit: StatusStale, nothing written.
// **On push failure:** the local branch is put back to its old commit and an
// error says nothing was saved. Where origin's branch is ahead, the local one is brought to
// it; with a base the answer is StatusStale then.
// **On error:** a malformed request, an unknown draft or a git failure.
func (r *Repo) WriteMeta(id string, base *string, ops []MetaOp, authorName, authorEmail string) (MetaWriteResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.draftDirLocked(id); err != nil {
		return MetaWriteResult{}, err
	}
	return r.writeMetaLocked(id, base, ops, authorName, authorEmail, true)
}

// writeMetaLocked is WriteMeta with r.mu held and the draft already checked.
// With push false the commit stays local: Commit pushes a new draft's details
// together with the draft branch, in one atomic push.
func (r *Repo) writeMetaLocked(id string, base *string, ops []MetaOp, authorName, authorEmail string, push bool) (MetaWriteResult, error) {
	if len(ops) == 0 {
		return MetaWriteResult{}, fmt.Errorf("gitrepo: no details ops to write")
	}
	branch := r.metaBranch(id)
	ref := "refs/heads/" + branch
	old, err := r.refShaLocked(ref)
	if err != nil {
		return MetaWriteResult{}, err
	}
	if base != nil && *base != old {
		return MetaWriteResult{Status: StatusStale, Version: old}, nil
	}
	files := map[string]string{}
	if old != "" {
		if files, err = r.metaTreeLocked(old); err != nil {
			return MetaWriteResult{}, err
		}
	}
	for _, op := range ops {
		name := op.Name
		if err := checkMetaName(name); err != nil {
			return MetaWriteResult{}, err
		}
		switch op.Op {
		case MetaPut:
			if files[name], err = r.hashBlobLocked(op.Content); err != nil {
				return MetaWriteResult{}, err
			}
		case MetaAppend:
			var cur []byte
			if blob, ok := files[name]; ok {
				s, err := run(r.mainDir, "cat-file", "blob", blob)
				if err != nil {
					return MetaWriteResult{}, err
				}
				cur = []byte(s)
			}
			if files[name], err = r.hashBlobLocked(append(cur, op.Content...)); err != nil {
				return MetaWriteResult{}, err
			}
		case MetaDelete:
			delete(files, name)
			for f := range files {
				if strings.HasPrefix(f, name+"/") {
					delete(files, f)
				}
			}
		default:
			return MetaWriteResult{}, fmt.Errorf("gitrepo: unknown details op %q", op.Op)
		}
	}
	tree, err := r.mktreeLocked(files)
	if err != nil {
		return MetaWriteResult{}, err
	}
	if old != "" {
		if oldTree, err := run(r.mainDir, "rev-parse", old+"^{tree}"); err == nil && strings.TrimSpace(oldTree) == tree {
			return MetaWriteResult{Status: StatusWritten, Version: old}, nil
		}
	}
	args := []string{"commit-tree", tree, "-m", "details: " + id}
	if old != "" {
		args = append(args, "-p", old)
	}
	out, err := runAuthored(r.mainDir, authorName, authorEmail, args...)
	if err != nil {
		return MetaWriteResult{}, err
	}
	next := strings.TrimSpace(out)
	oldArg := old
	if oldArg == "" {
		oldArg = strings.Repeat("0", len(next))
	}
	if _, err := run(r.mainDir, "update-ref", ref, next, oldArg); err != nil {
		return MetaWriteResult{}, err
	}
	if !push {
		return MetaWriteResult{Status: StatusWritten, Version: next}, nil
	}
	if _, perr := run(r.mainDir, "push", "-q", "origin", ref+":"+ref); perr != nil {
		if got, err := r.originHeadLocked(branch); err != nil || got != next {
			if old == "" {
				_, _ = run(r.mainDir, "update-ref", "-d", ref, next)
			} else {
				_, _ = run(r.mainDir, "update-ref", ref, old, next)
			}
			if err != nil || got == "" || got == old || old == "" {
				return MetaWriteResult{}, fmt.Errorf("gitrepo: push draft details: %w (nothing was saved)", perr)
			}
			at := r.levelWithOriginLocked(branch, old)
			if at == "" {
				return MetaWriteResult{}, fmt.Errorf("gitrepo: push draft details: %w (nothing was saved)", perr)
			}
			if _, err := run(r.mainDir, "update-ref", ref, at, old); err != nil {
				return MetaWriteResult{}, err
			}
			if base != nil {
				return MetaWriteResult{Status: StatusStale, Version: at}, nil
			}
			return MetaWriteResult{}, fmt.Errorf("gitrepo: origin had details of draft %q that were not here; they are now, so try again (nothing was saved)", id)
		}
	}
	return MetaWriteResult{Status: StatusWritten, Version: next}, nil
}

// dropMetaLocked deletes a draft's details branch locally and, when remote
// is set, best effort on origin. It is a no-op for a draft with no details.
func (r *Repo) dropMetaLocked(id string, remote bool) {
	branch := r.metaBranch(id)
	_, _ = run(r.mainDir, "update-ref", "-d", "refs/heads/"+branch)
	if remote {
		_, _ = run(r.mainDir, "push", "-q", "origin", "--delete", branch)
	}
}

// newDraftMeta is the op list for a new draft's first details commit: the
// caller's ops, preceded by a default draft.json (creator, created time, name
// = the message subject, no assignee) unless the caller puts its own.
func newDraftMeta(id string, req CommitRequest) []MetaOp {
	for _, op := range req.Meta {
		if op.Op == MetaPut && op.Name == draftFile {
			return req.Meta
		}
	}
	creator := strings.TrimSpace(req.AuthorEmail)
	if creator == "" {
		creator = strings.TrimSpace(req.AuthorName)
	}
	b, _ := json.Marshal(draftDetails{
		Schema: 1, ID: id, Creator: creator,
		Created: time.Now().UTC().Format(time.RFC3339),
		Name:    subject(req.Message),
	})
	return append([]MetaOp{{Op: MetaPut, Name: draftFile, Content: b}}, req.Meta...)
}

// refShaLocked returns the commit ref names, or "" when it does not exist.
func (r *Repo) refShaLocked(ref string) (string, error) {
	out, err := run(r.mainDir, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// metaTreeLocked maps every file name in commit's tree to its blob id.
func (r *Repo) metaTreeLocked(commit string) (map[string]string, error) {
	raw, err := run(r.mainDir, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for _, rec := range strings.Split(raw, "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		if f := strings.Fields(meta); len(f) == 3 && f[1] == "blob" {
			files[p] = f[2]
		}
	}
	return files, nil
}

// hashBlobLocked stores content as a blob and returns its id.
func (r *Repo) hashBlobLocked(content []byte) (string, error) {
	cmd := gitCommand(commandLimit, "-C", r.mainDir, "hash-object", "-w", "--stdin")
	cmd.Stdin = bytes.NewReader(content)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git hash-object: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// mktreeLocked builds the tree for files (name -> blob id, names with
// slashes nest) and returns its id.
//
// **On error:** a name is both a file and a folder, or git failed.
func (r *Repo) mktreeLocked(files map[string]string) (string, error) {
	dirs := map[string]map[string]string{}
	var recs []string
	leaves := map[string]bool{}
	for p, blob := range files {
		first, rest, nested := strings.Cut(p, "/")
		if !nested {
			leaves[first] = true
			recs = append(recs, "100644 blob "+blob+"\t"+first)
			continue
		}
		if dirs[first] == nil {
			dirs[first] = map[string]string{}
		}
		dirs[first][rest] = blob
	}
	names := make([]string, 0, len(dirs))
	for n := range dirs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if leaves[n] {
			return "", fmt.Errorf("gitrepo: details name %q is both a file and a folder", n)
		}
		sub, err := r.mktreeLocked(dirs[n])
		if err != nil {
			return "", err
		}
		recs = append(recs, "040000 tree "+sub+"\t"+n)
	}
	cmd := gitCommand(commandLimit, "-C", r.mainDir, "mktree", "-z")
	cmd.Stdin = strings.NewReader(strings.Join(recs, "\x00") + "\x00")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if len(recs) == 0 {
		cmd.Stdin = strings.NewReader("")
	}
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git mktree: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}
