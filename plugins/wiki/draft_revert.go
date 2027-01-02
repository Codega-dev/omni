package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

const statusReverted = "reverted"

// maxRevertAttempts is a revert's tries when saves land in between.
const maxRevertAttempts = 3

// revertOutcome is wiki.draft.revert's answer.
type revertOutcome struct {
	Status string `json:"status"`
	Draft  string `json:"draft"`
	Head   string `json:"head"`
	// Versions are the files' versions now, "" for one the draft had added.
	Versions map[string]string `json:"versions,omitempty"`
}

// draftRevert is wiki.draft.revert: an editor takes a draft's changes to some
// files back, in one commit. A changed file is again as it was published, a
// deleted one is back, and one the draft added is gone.
//
// Request: { draft, paths, head? }. paths are files of draft.details' changes,
// images included. Answer: {status: "reverted", draft, head, versions}, or
// {status: "moved", head} when head was sent and is not the draft's commit;
// nothing was written then.
//
// "As it was published" is the published version the draft began from or last took
// in, not a newer one: the file is then none of the draft's changes, and
// publishing leaves the published page as it is.
//
// The change is not validated, unlike a save. What the draft goes back to is
// published, and an error it brings back or a link it leaves broken stops the
// publish.
//
// A page that comes back has its comments again, and the review of one that goes
// is set aside like a deleted page's.
//
// **On a path the draft does not change:** an error; nothing is written.
// **On error:** a malformed request, an unknown draft or a git failure.
func (s *server) draftRevert(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string   `json:"draft"`
		Paths []string `json:"paths"`
		Head  string   `json:"head"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	if len(req.Paths) == 0 {
		return nil, errors.New("wiki: revert: paths is required")
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	for range maxRevertAttempts {
		ch, err := s.changes(ctx, draft)
		if err != nil {
			return nil, fmt.Errorf("wiki: revert in draft %s: %w", draft, err)
		}
		if req.Head != "" && ch.Head != req.Head {
			return json.Marshal(revertOutcome{Status: statusMoved, Draft: draft, Head: ch.Head})
		}
		out, err := s.revertAt(ctx, draft, ch, req.Paths)
		if err != nil {
			return nil, fmt.Errorf("wiki: revert in draft %s: %w", draft, err)
		}
		if out != nil {
			return json.Marshal(out)
		}
	}
	return nil, fmt.Errorf("wiki: revert in draft %s: the draft kept changing; try again", draft)
}

// revertAt reverts paths in the draft as ch describes it; nil and no error when
// the draft has moved since.
func (s *server) revertAt(ctx context.Context, draft string, ch backend.Changes, paths []string) (*revertOutcome, error) {
	changed := map[string]backend.Change{}
	for _, f := range visibleChanges(ch) {
		changed[f.Path] = f
	}
	job := saveJob{draft: draft}
	var ops []backend.CommitOp
	var back []string // the deleted pages that are restored
	seen := map[string]bool{}
	for _, p := range paths {
		f, ok := changed[p]
		if !ok {
			return nil, plugin.Refusef(plugin.CodeNotAllowed, "the draft does not change %s", p)
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		if f.OldVersion == "" {
			ops = append(ops, backend.CommitOp{Op: backend.OpRemove, Path: p, Base: &f.Version})
			job.deletes = append(job.deletes, fileDelete{path: p})
			continue
		}
		was, err := s.pageCopy(ctx, f.OldVersion)
		if err != nil {
			return nil, fmt.Errorf("read %s as it was published: %w", p, err)
		}
		ops = append(ops, backend.CommitOp{Op: backend.OpWrite, Path: p, Content: was.Bytes, Base: &f.Version})
		if f.Version == "" && canReview(p) {
			back = append(back, p)
		}
	}
	job.deletes = slices.DeleteFunc(job.deletes, func(d fileDelete) bool { return !canReview(d.path) })
	reviews, err := s.planSaveReviews(ctx, job, nil)
	if err != nil {
		return nil, err
	}
	res, err := s.commit(ctx, backend.CommitRequest{
		Worktree: draft, ExpectHead: ch.Head, Message: "Revert " + strings.Join(paths, ", ") + " to what is published", Ops: ops,
	})
	if err != nil {
		return nil, err
	}
	switch res.Status {
	case backend.StatusCommitted:
	case backend.StatusMoved, backend.StatusStale:
		return nil, nil
	default:
		return nil, fmt.Errorf("the git plugin answered %q", res.Status)
	}
	var saved saveOutcome
	s.saveReviews(ctx, draft, reviews, &saved) // which logs what goes wrong
	if err := s.reviewsBack(ctx, draft, back); err != nil {
		log.Printf("wiki: draft %s: the comments of restored pages: %v", draft, err)
	}
	s.announce(draft, res.Commit, paths)
	return &revertOutcome{Status: statusReverted, Draft: draft, Head: res.Commit, Versions: res.Versions}, nil
}

// reviewsBack gives restored pages the reviews that were set aside when the draft
// deleted them. A page that has one again keeps it.
func (s *server) reviewsBack(ctx context.Context, draft string, pages []string) error {
	if len(pages) == 0 {
		return nil
	}
	if _, err := s.draftFiles(); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewSaveTime)
	defer cancel()
	defer s.lockReview(draft)()
	var names []string
	for _, p := range pages {
		names = append(names, reviewFile(reviewDir, p), reviewFile(reviewGoneDir, p))
	}
	for range maxReviewAttempts {
		st, err := s.readMeta(ctx, draft, names...)
		if err != nil {
			return err
		}
		var ops []backend.MetaOp
		for _, p := range pages {
			now, gone := reviewFile(reviewDir, p), reviewFile(reviewGoneDir, p)
			if len(st.Files[gone]) > 0 && len(st.Files[now]) == 0 {
				ops = append(ops, backend.MetaOp{Op: backend.MetaPut, Name: now, Content: st.Files[gone]}, backend.MetaOp{Op: backend.MetaDelete, Name: gone})
			}
		}
		if len(ops) == 0 {
			return nil
		}
		res, err := s.writeMeta(ctx, draft, &st.Version, ops)
		if err != nil || res.Status == backend.MetaWritten {
			return err
		}
	}
	return errors.New("the draft's details kept changing")
}
