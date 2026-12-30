package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/merge"
	"example.com/omni-plugin-wiki/internal/review"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
	"github.com/ricochet2200/glimmer/editors"
)

// Bringing the published pages' changes into a draft, and settling what both
// changed.
//
// git merges what it can. For a page it cannot, internal/merge does: the draft
// keeps its text, and the published text of each clash becomes a suggested edit
// on the page, by publishedBy. People settle those like any suggestion, and
// until then the publish gate refuses the draft (suggestionsGate). What cannot
// be a suggestion is answered as a choice, and nothing is written until the
// caller has made all of them.
//
// **invariant:** a published text that lost to the draft's in a merge is in the
// draft's details before the merge is committed: whatever stops a sync, no
// merge exists whose clashes nobody can see.

const (
	statusSynced   = "synced"
	statusUpToDate = "up_to_date"

	// publishedBy is who the suggestions of a sync are by. It is no user id, so
	// a client shows it as it is.
	publishedBy = "The published page"

	syncMessage = "Bring in the published changes"
)

// takenChoice is one choice of a request.
type takenChoice struct {
	Path string     `json:"path"`
	Kind merge.Kind `json:"kind"`
	Key  string     `json:"key"`
	Take merge.Side `json:"take"`
}

// syncOutcome is wiki.draft.sync's answer.
type syncOutcome struct {
	Status string `json:"status"`
	Draft  string `json:"draft"`
	// Head is the draft's commit now, and Trunk the published commit it was
	// merged with, or clashes with.
	Head  string `json:"head,omitempty"`
	Trunk string `json:"trunk,omitempty"`
	// Suggestions are the pages on which clashes became suggestions (synced), or
	// still wait from an earlier sync (unresolved).
	Suggestions []pendingPage `json:"suggestions,omitempty"`
	// Choices (conflict) are what has to be chosen before anything is merged.
	Choices []merge.Choice `json:"choices,omitempty"`
	Message string         `json:"message,omitempty"`
}

// draftSync is wiki.draft.sync: an editor brings the published pages' changes
// into a draft, as one merge commit.
//
// Request: { draft, head?, trunk?, choices?: [{ path, kind, key?, take }] }.
// choices answer an earlier conflict: take is "draft" or "published", and head
// and trunk are that answer's. When either has moved since, the choices were
// made about other text; they are not used and the answer is a new conflict.
//
// Answers, always as data:
//   - {status: "synced", head, trunk, suggestions}: merged. suggestions are the
//     pages where both sides changed the same text. The draft has its own text
//     there and the published one is suggested; undecided, they stop a publish.
//   - {status: "up_to_date"}: nothing published is missing from the draft.
//   - {status: "conflict", head, trunk, choices: [{path, kind, key?, draft,
//     published, draft_version?, published_version?}]}: kind "setting" is a
//     front-matter key (all of it without key), "text" places in a table or code
//     block, "file" a file one side deleted, or one that is no page. Nothing was
//     written.
//     The page sync_questions.glimmer.go asks a person about them: see clashRows.
//   - {status: "unresolved", suggestions, message}: suggestions of an earlier
//     sync are still undecided. Nothing was written: merging again would lose
//     what they are about.
//   - {status: "moved", head}: a save landed meanwhile. Nothing was written.
//
// The merged draft may have errors neither side had, such as a link to a page
// the other deleted. That does not stop a sync, which must stay possible to mend
// them; it stops the publish.
//
// **Requires:** draft existing; the git backend.
// **Ensures:** the published pages are not changed. A `signed:` key the draft
// holds on a clashing page gives way to the published one (see mergeTrunk).
// A scheduled publish stays when nothing clashed; anything a person decided
// cancels it, like every other change of the draft.
//
// **On error:** a malformed request, an unknown draft or a git failure.
func (s *server) draftSync(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft   string        `json:"draft"`
		Head    string        `json:"head"`
		Trunk   string        `json:"trunk"`
		Choices []takenChoice `json:"choices"`
	}
	var ask clashAsk
	if err := json.Unmarshal(body, &ask); err != nil {
		return nil, err
	}
	if ask.Rows {
		return json.Marshal(clashRows(ask, s.titled(ctx, strings.TrimSpace(ask.Draft))))
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	for _, c := range req.Choices {
		if c.Take != merge.Draft && c.Take != merge.Published {
			return nil, fmt.Errorf("wiki: sync: %s: take must be %q or %q", c.Path, merge.Draft, merge.Published)
		}
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	// A publish of the draft reads and writes the same commits.
	defer s.signs.lock(draft, "\x00publish")()
	out, err := s.syncDraft(ctx, draft, req.Head, req.Trunk, req.Choices)
	if err != nil {
		return nil, fmt.Errorf("wiki: bring the published changes into draft %s: %w", draft, err)
	}
	return json.Marshal(out)
}

func (s *server) syncDraft(ctx context.Context, draft, head, trunk string, choices []takenChoice) (syncOutcome, error) {
	ch, err := s.changes(ctx, draft)
	if err != nil {
		return syncOutcome{}, err
	}
	out := syncOutcome{Draft: draft, Head: ch.Head, Trunk: ch.Trunk}
	if ch.Base == ch.Trunk {
		out.Status = statusUpToDate
		return out, nil
	}
	tally, err := s.tallyReviews(ctx, draft)
	if err != nil {
		return syncOutcome{}, err
	}
	for _, p := range tally.pending {
		if p.Published > 0 {
			out.Suggestions = append(out.Suggestions, pendingPage{Path: p.Path, Count: p.Published, Published: p.Published})
		}
	}
	if len(out.Suggestions) > 0 {
		out.Status, out.Message = statusUnresolved, describePending(out.Suggestions)
		return out, nil
	}
	req := backend.CommitRequest{Worktree: draft, ExpectHead: ch.Head, MergeTrunk: ch.Trunk, Message: syncMessage}
	res, err := s.commit(ctx, req)
	if err != nil {
		return syncOutcome{}, err
	}
	if res.Status != backend.StatusConflict {
		if res.Status == backend.StatusCommitted {
			s.moveSchedule(ctx, draft, ch.Head, res.Commit)
		}
		return s.synced(out, res)
	}
	if head != ch.Head || trunk != ch.Trunk {
		choices = nil
	}
	m, err := s.mergeFiles(ctx, res.Files, choices)
	if err != nil {
		return syncOutcome{}, err
	}
	if len(m.open) > 0 {
		out.Status, out.Choices = statusConflict, m.open
		return out, nil
	}
	defer s.lockReview(draft)()
	undo, err := s.suggestPublished(ctx, draft, m.suggested)
	if err != nil {
		return syncOutcome{}, err
	}
	for p, sugs := range m.suggested {
		out.Suggestions = append(out.Suggestions, pendingPage{Path: p, Count: len(sugs), Published: len(sugs)})
	}
	slices.SortFunc(out.Suggestions, func(a, b pendingPage) int { return strings.Compare(a.Path, b.Path) })
	req.Ops = m.ops
	res, err = s.commit(ctx, req)
	if err != nil {
		// The answer may be lost and the merge made. Unless it is known that it
		// was not, the suggestions stay.
		now, cerr := s.changes(context.WithoutCancel(ctx), draft)
		if cerr == nil && now.Base == ch.Trunk {
			return s.synced(out, backend.CommitResult{Status: backend.StatusCommitted, Commit: now.Head})
		}
		if cerr == nil {
			undo()
		}
		return syncOutcome{}, err
	}
	if res.Status != backend.StatusCommitted {
		undo()
		out.Suggestions = nil
	}
	return s.synced(out, res)
}

// synced is out for what the git plugin answered to the merge.
func (s *server) synced(out syncOutcome, res backend.CommitResult) (syncOutcome, error) {
	switch res.Status {
	case backend.StatusCommitted:
		out.Status, out.Head = statusSynced, res.Commit
		s.announce(out.Draft, res.Commit, nil)
	case backend.StatusMoved, backend.StatusStale:
		out.Status, out.Head = statusMoved, res.Head
	case backend.StatusTrunkMoved:
		return syncOutcome{}, errors.New("the published pages changed meanwhile; try again")
	default:
		return syncOutcome{}, fmt.Errorf("the git plugin answered %q", res.Status)
	}
	return out, nil
}

// mergedFiles is what becomes of the files git could not merge.
type mergedFiles struct {
	ops       []backend.CommitOp
	suggested map[string][]editors.ReviewSuggestion // by page
	open      []merge.Choice
}

// mergeFiles merges the files of a conflict, with the choices made so far.
func (s *server) mergeFiles(ctx context.Context, files []backend.ConflictFile, choices []takenChoice) (mergedFiles, error) {
	taken := func(path string, kind merge.Kind, key string) merge.Side {
		for _, c := range choices {
			if c.Path == path && c.Kind == kind && c.Key == key {
				return c.Take
			}
		}
		return ""
	}
	out := mergedFiles{suggested: map[string][]editors.ReviewSuggestion{}}
	for _, f := range files {
		var base, draft, trunk sign.Page
		for _, v := range []struct {
			to      *sign.Page
			version string
		}{{&base, f.BaseVersion}, {&draft, f.DraftVersion}, {&trunk, f.TrunkVersion}} {
			var err error
			if *v.to, err = s.pageCopy(ctx, v.version); err != nil {
				return out, fmt.Errorf("read %s: %w", f.Path, err)
			}
		}
		isPage := strings.HasSuffix(f.Path, ".md") && draft.Exists && trunk.Exists && canReview(f.Path) &&
			utf8.Valid(base.Bytes) && utf8.Valid(draft.Bytes) && utf8.Valid(trunk.Bytes)
		if !isPage {
			side := taken(f.Path, merge.File, "")
			if isArchived(f.Path) {
				side = merge.Published // the archive never changes in a draft
			}
			page := trunk
			switch side {
			case merge.Published:
			case merge.Draft:
				page = draft
			default:
				out.open = append(out.open, merge.Choice{Path: f.Path, Kind: merge.File, DraftVersion: f.DraftVersion, PublishedVersion: f.TrunkVersion})
				continue
			}
			if page.Exists {
				out.ops = append(out.ops, backend.CommitOp{Op: backend.OpWrite, Path: f.Path, Content: page.Bytes})
			} else {
				out.ops = append(out.ops, backend.CommitOp{Op: backend.OpRemove, Path: f.Path})
			}
			continue
		}
		mine := draft.Bytes
		if kept, err := sign.KeepSigned(draft.Bytes, base.Bytes); err == nil {
			mine = kept
		}
		r, err := merge.Page(f.Path, base.Bytes, mine, trunk.Bytes, taken, publishedBy, s.clock().Unix())
		if err != nil {
			return out, err
		}
		out.open = append(out.open, r.Open...)
		out.ops = append(out.ops, backend.CommitOp{Op: backend.OpWrite, Path: f.Path, Content: r.Text, Base: &f.DraftVersion})
		if len(r.Suggested) > 0 {
			out.suggested[f.Path] = r.Suggested
		}
	}
	return out, nil
}

// clock is the time reviews are stamped with.
func (s *server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// suggestPublished adds suggestions to the pages' reviews in the draft's
// details, in one write. undo takes them out again, if nobody has written there
// since.
//
// **Requires:** the caller holds lockReview(draft).
// **On error:** a stored review that cannot be read, one that would be too big,
// or details that kept changing. Nothing was written.
func (s *server) suggestPublished(ctx context.Context, draft string, pages map[string][]editors.ReviewSuggestion) (undo func(), err error) {
	if len(pages) == 0 {
		return func() {}, nil
	}
	var names []string
	for p := range pages {
		names = append(names, reviewFile(reviewDir, p))
	}
	for range maxReviewAttempts {
		st, err := s.readMeta(ctx, draft, names...)
		if err != nil {
			return nil, err
		}
		var ops, back []backend.MetaOp
		for p, sugs := range pages {
			name := reviewFile(reviewDir, p)
			stored, err := review.Parse(st.Files[name])
			if err != nil {
				return nil, reviewError(p, err)
			}
			raw, err := review.Encode(editors.MergeReview(stored, editors.Review{Suggestions: sugs}))
			if err != nil {
				return nil, reviewError(p, err)
			}
			ops = append(ops, backend.MetaOp{Op: backend.MetaPut, Name: name, Content: raw})
			if had := st.Files[name]; len(had) > 0 {
				back = append(back, backend.MetaOp{Op: backend.MetaPut, Name: name, Content: had})
			} else {
				back = append(back, backend.MetaOp{Op: backend.MetaDelete, Name: name})
			}
		}
		res, err := s.writeMeta(ctx, draft, &st.Version, ops)
		if err != nil {
			return nil, err
		}
		if res.Status != backend.MetaWritten {
			continue
		}
		return func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewSaveTime)
			defer cancel()
			if undone, err := s.writeMeta(ctx, draft, &res.Version, back); err != nil || undone.Status != backend.MetaWritten {
				// They are true all the same: the published page does say this.
				log.Printf("wiki: draft %s: suggestions of a sync that was not made are left: %q %v", draft, undone.Status, err)
			}
		}, nil
	}
	return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: the comments of draft %s kept changing; try again", draft)
}
