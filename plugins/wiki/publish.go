package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// The publish gate and the draft roles (decision 3, invariant: trunk changes
// only through a validated publish by a publisher).
//
// The caller's identity carries no roles, so who may publish is decided by
// the server's per-handler invoke grant, and the handler name is the gate:
//   - wiki.draft.publish, wiki.draft.discard_any and wiki.can_publish are the
//     publisher handlers (publisherHandlers); roles.txt grants them to
//     wiki_publisher, and to wiki_editor only inside the marked block that
//     the owner's day-one decision keeps until publishers are named.
//   - wiki.draft.discard lets anyone holding it discard only a draft they
//     created.

// publisherHandlers are the handlers only a publisher should hold. roles.txt
// grants them to wiki_publisher; roles_test.go pins that.
var publisherHandlers = []string{"wiki.draft.publish", "wiki.draft.discard_any", "wiki.can_publish"}

// draftGate is the part of the git plugin the publish gate and the discard
// rule need beyond ContentSource. *backend.GitContentSource implements it;
// tests substitute fakes. Nil on the server backend.
type draftGate interface {
	Changes(ctx context.Context, draft string) (backend.Changes, error)
	Publish(ctx context.Context, req backend.PublishRequest) (backend.PublishResult, error)
	DraftDetails(ctx context.Context, draft string) (backend.DraftDetails, error)
	Drafts(ctx context.Context) ([]backend.DraftRow, error)
	ReadMeta(ctx context.Context, draft string) (backend.MetaState, error)
	WriteMeta(ctx context.Context, draft string, base *string, ops []backend.MetaOp) (backend.MetaWriteResult, error)
}

const (
	// maxPublishAttempts bounds re-validation when trunk moves between the
	// gate's validation and git.publish.
	maxPublishAttempts = 3
	// maxReadAttempts bounds the reads of a draft check when a save or a
	// publish lands between its git.changes and its snapshots.
	maxReadAttempts = 3
)

// Publish statuses beyond the save statuses.
const (
	statusPublished  = "published"
	statusTrunkMoved = "trunk_moved"
	statusConflict   = "conflict"
)

var errDraftsNeedGit = errors.New("wiki: drafts require the git backend")

// draftCheck is a scope-draft validation pinned to the commits it read.
type draftCheck struct {
	head, trunk string
	result      validate.Result
	// legacy are the paths under _drafts/ the draft adds or changes. Nothing
	// there may reach trunk (see moveLegacyComments).
	legacy []string
}

// checkDraft validates what publishing draft would produce (trunk plus the
// draft's own changes, then overlay and removed) against trunk.
//
// **Requires:** s.val and s.gate are set.
// **Ensures:** head and trunk are the commits the result describes: the
// draft's changes and both snapshots were read at the same pair, so the
// caller can pin a publish to them.
// **On error:** an unknown draft, a git failure, or a draft or trunk that
// kept moving for maxReadAttempts reads.
func (s *server) checkDraft(ctx context.Context, draft string, overlay map[string]string, removed []string) (draftCheck, error) {
	for range maxReadAttempts {
		ch, err := s.gate.Changes(ctx, draft)
		if err != nil {
			return draftCheck{}, fmt.Errorf("wiki: changes of draft %s: %w", draft, err)
		}
		trunk, err := s.val.Snapshot(ctx, "")
		if err != nil {
			return draftCheck{}, fmt.Errorf("wiki: read the published pages: %w", err)
		}
		tree, err := s.val.Snapshot(ctx, draft)
		if err != nil {
			return draftCheck{}, fmt.Errorf("wiki: read draft %s: %w", draft, err)
		}
		if trunk.Head != ch.Trunk || tree.Head != ch.Head {
			continue // a save or publish landed between the reads
		}
		seeds := map[string]bool{}
		changed := make([]string, 0, len(ch.Files))
		var legacy []string
		for _, f := range ch.Files {
			changed = append(changed, f.Path)
			seeds[f.Path] = true
			if f.Status != "D" && strings.HasPrefix(f.Path, legacyDraftsDir) {
				legacy = append(legacy, f.Path)
			}
		}
		for p := range overlay {
			seeds[p] = true
		}
		for _, p := range removed {
			seeds[p] = true
		}
		list := make([]string, 0, len(seeds))
		for p := range seeds {
			list = append(list, p)
		}
		sort.Strings(list)
		after := validate.DraftView(trunk, tree, changed, overlay, removed)
		res := validate.Validate(validate.NewView(trunk, nil, nil), after, list)
		return draftCheck{head: ch.Head, trunk: ch.Trunk, result: res, legacy: legacy}, nil
	}
	return draftCheck{}, fmt.Errorf("wiki: draft %s or the published pages kept changing while being checked; try again", draft)
}

// publishOutcome is wiki.draft.publish's answer for clients that send
// statuses: true.
type publishOutcome struct {
	Status string `json:"status"`
	Draft  string `json:"draft"`
	// OK is true only for a landed publish, the field older clients read.
	OK bool `json:"ok,omitempty"`
	// Commit is the merge commit (published).
	Commit string `json:"commit,omitempty"`
	// Head is the draft commit validated (invalid) or the draft's head now
	// (moved); Trunk is trunk now (trunk_moved, conflict) or the trunk
	// validated against (invalid).
	Head  string `json:"head,omitempty"`
	Trunk string `json:"trunk,omitempty"`
	// Files are the conflicted pages with their three versions (base, draft,
	// trunk), each readable with wiki.page {version}, so a client can merge
	// without another round trip.
	Files       []backend.ConflictFile `json:"files,omitempty"`
	NewErrors   []pathFinding          `json:"new_errors,omitempty"`
	Diagnostics []validate.FileResult  `json:"diagnostics,omitempty"`
	Counts      *validate.Counts       `json:"counts,omitempty"`
}

// draftPublish is wiki.draft.publish, the publish gate (publisher only, by
// its invoke grant).
//
// Request: { draft, message?, statuses? }. The gate validates the draft at
// its head against trunk (checkDraft) and refuses when publishing would add
// any new error. Otherwise it calls git.publish pinned to the two commits it
// validated (expect_head, expect_trunk), so no later save or publish slips
// in. When trunk moved in between it validates again, at most
// maxPublishAttempts times in all.
//
// Answers: a landed publish is {ok: true, status: "published", draft,
// commit}. With statuses: true every refusal is data too: {status:
// "invalid", new_errors, diagnostics, counts}, {status: "moved", head} (a save
// landed after validation; review it and publish again), {status:
// "trunk_moved", trunk}, or {status: "conflict", trunk, files: [{path,
// base_version, draft_version, trunk_version}]}. Without it (clients that
// predate statuses) each refusal is an error naming what to fix, so it is
// never taken for a publish. The draft is kept on every refusal.
//
// **Requires:** draft non-blank; the git backend.
// **Ensures:** trunk changes only through git.publish with expect_head set to
// a draft commit whose publish result had no new errors.
// **On error:** a malformed request, an unknown draft, a git failure, or a
// push that did not land.
func (s *server) draftPublish(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft    string `json:"draft"`
		Message  string `json:"message"`
		Statuses bool   `json:"statuses"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	if s.gate == nil || s.val == nil {
		return nil, errDraftsNeedGit
	}
	out, err := s.publishGate(ctx, draft, strings.TrimSpace(req.Message))
	if err != nil {
		return nil, err
	}
	if out.Status != statusPublished && !req.Statuses {
		return nil, publishRefusal(out)
	}
	return json.Marshal(out)
}

// publishGate validates and publishes; see draftPublish.
//
// A draft's legacy comments file is moved into its details first (see
// moveLegacyComments), so a draft holding only that file still publishes and
// the file never reaches trunk. A draft that still adds or changes any other
// path under _drafts/ is refused (NOT_ALLOWED, with or without statuses).
func (s *server) publishGate(ctx context.Context, draft, message string) (publishOutcome, error) {
	if err := s.moveLegacyComments(ctx, draft); err != nil {
		return publishOutcome{}, fmt.Errorf("wiki: publish draft %s: %w", draft, err)
	}
	for attempt := 1; ; attempt++ {
		chk, err := s.checkDraft(ctx, draft, nil, nil)
		if err != nil {
			return publishOutcome{}, err
		}
		if len(chk.legacy) > 0 {
			return publishOutcome{}, plugin.Refusef(plugin.CodeNotAllowed,
				"wiki: publish %s refused: the draft holds %s, and nothing under %s may reach the published pages; "+
					"a publisher can discard the draft", draft, strings.Join(chk.legacy, ", "), legacyDraftsDir)
		}
		if chk.result.Counts.NewErrors > 0 {
			return publishOutcome{
				Status: statusInvalid, Draft: draft, Head: chk.head, Trunk: chk.trunk,
				NewErrors: newErrors(chk.result), Diagnostics: chk.result.Files, Counts: &chk.result.Counts,
			}, nil
		}
		res, err := s.gate.Publish(ctx, backend.PublishRequest{
			Draft: draft, ExpectHead: chk.head, ExpectTrunk: chk.trunk, Message: message,
		})
		if err != nil {
			return publishOutcome{}, fmt.Errorf("wiki: publish draft %s: %w", draft, err)
		}
		switch res.Status {
		case backend.PublishPublished:
			if err := s.reload(); err != nil {
				log.Printf("wiki: reload after publish %s: %v", draft, err)
			}
			return publishOutcome{Status: statusPublished, Draft: draft, OK: true, Commit: res.Commit}, nil
		case backend.PublishTrunkMoved:
			if attempt < maxPublishAttempts {
				continue
			}
			return publishOutcome{Status: statusTrunkMoved, Draft: draft, Trunk: res.Trunk}, nil
		case backend.PublishMoved:
			return publishOutcome{Status: statusMoved, Draft: draft, Head: res.Head}, nil
		default: // conflict; Publish answers no other status
			return publishOutcome{Status: statusConflict, Draft: draft, Trunk: res.Trunk, Files: res.Files}, nil
		}
	}
}

// publishRefusal is the error a client that predates statuses gets for a
// refused publish.
func publishRefusal(out publishOutcome) error {
	switch out.Status {
	case statusInvalid:
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: publish %s refused: %s; fix them in the draft and publish again",
			out.Draft, describeNewErrors(out.NewErrors))
	case statusMoved:
		return fmt.Errorf("wiki: publish %s: the draft changed while publishing; review it and publish again; the draft was kept", out.Draft)
	case statusTrunkMoved:
		return fmt.Errorf("wiki: publish %s: the published pages kept changing; publish again; the draft was kept", out.Draft)
	default:
		paths := make([]string, 0, len(out.Files))
		for _, f := range out.Files {
			paths = append(paths, f.Path)
		}
		if len(paths) == 0 {
			return fmt.Errorf("wiki: publish %s conflicts with the published pages; the draft was kept", out.Draft)
		}
		return fmt.Errorf("wiki: publish %s conflicts with the published pages in %s; the draft was kept",
			out.Draft, strings.Join(paths, ", "))
	}
}

// canPublish is wiki.can_publish, the publisher probe: {publisher: true}.
// Only publishers hold its invoke grant, so a refusal by the server means
// the caller is not a publisher. The identity envelope carries no roles, so
// a probe is the only way a client can learn it.
func (s *server) canPublish(context.Context, []byte) ([]byte, error) {
	return []byte(`{"publisher":true}`), nil
}

// draftDiscard is wiki.draft.discard: an editor discards a draft they
// created (decision 3). Request: { draft }. Answer: { ok: true }.
//
// The creator is draft.json's creator on the draft's details branch, which
// the git plugin writes when the draft is made. A draft with no recorded
// creator can be discarded only with wiki.draft.discard_any.
//
// **Requires:** draft non-blank; the git backend.
// **On another person's draft:** CodedError NOT_ALLOWED; nothing changes.
func (s *server) draftDiscard(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, err
	}
	if s.gate == nil {
		return nil, errDraftsNeedGit
	}
	d, err := s.gate.DraftDetails(ctx, draft)
	if err != nil {
		return nil, fmt.Errorf("wiki: discard draft %s: %w", draft, err)
	}
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok || !isCreator(d.Creator, id) {
		return nil, plugin.Refusef(plugin.CodeNotAllowed,
			"wiki: discard %s: only the person who created this draft, or a publisher, can discard it", draft)
	}
	return s.discard(ctx, draft)
}

// draftDiscardAny is wiki.draft.discard_any: a publisher discards anyone's
// draft (publisher only, by its invoke grant). Request: { draft }.
func (s *server) draftDiscardAny(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, err
	}
	return s.discard(ctx, draft)
}

func (s *server) discard(ctx context.Context, draft string) ([]byte, error) {
	if err := s.src.DiscardDraft(ctx, draft); err != nil {
		if errors.Is(err, backend.ErrNotSupported) {
			return nil, errDraftsNeedGit
		}
		return nil, fmt.Errorf("wiki: discard draft %s: %w", draft, err)
	}
	return []byte(`{"ok":true}`), nil
}

// draftArg reads a { draft } request.
func draftArg(body []byte) (string, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return "", errors.New("wiki: draft is required")
	}
	return draft, nil
}

// isCreator reports whether the caller is the draft's recorded creator. The
// git plugin records the author email the wiki forwards (authorOf), else the
// author name, which for a caller with no email is the user id.
func isCreator(creator string, id plugin.Identity) bool {
	creator = strings.TrimSpace(creator)
	if creator == "" {
		return false
	}
	if id.Email != "" {
		return strings.EqualFold(creator, strings.TrimSpace(id.Email))
	}
	return id.UserID != "" && creator == id.UserID
}
