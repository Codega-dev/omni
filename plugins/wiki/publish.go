package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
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
var publisherHandlers = []string{"wiki.draft.publish", "wiki.draft.schedule", "wiki.draft.discard_any", "wiki.can_publish"}

const (
	// maxPublishAttempts bounds re-validation when trunk moves between the
	// gate's validation and git.publish.
	maxPublishAttempts = 3
	// maxPublishPasses bounds the passes of one publish. Each attempt takes at
	// most four: put a signed key back, merge trunk, write signed keys, publish.
	maxPublishPasses = 4 * maxPublishAttempts
	// maxReadAttempts bounds the reads of a draft check when a save or a
	// publish lands between its git.changes and its snapshots.
	maxReadAttempts = 3
)

// Publish statuses beyond the save statuses.
const (
	statusPublished  = "published"
	statusTrunkMoved = "trunk_moved"
	statusConflict   = "conflict"
	// statusUnsigned: a page lacks signatures it needs, or that cannot be told.
	statusUnsigned = "unsigned"
	// statusUnresolved: a page has suggestions nobody has accepted or declined.
	statusUnresolved = "unresolved"
	// statusChangeLog: a page of a guide changes, and the guide's own page does not.
	statusChangeLog = "change_log"
)

// draftCheck is a scope-draft validation pinned to the commits it read.
type draftCheck struct {
	head, trunk string
	result      validate.Result
	// legacy are the paths under _drafts/ the draft adds or changes. Nothing
	// there may reach trunk (see moveLegacyComments).
	legacy []string
	trees  draftTrees
}

// checkDraft validates what publishing draft would produce (trunk plus the
// draft's own changes, then overlay and removed) against trunk.
//
// **Requires:** s.val is set and the store has drafts.
// **Ensures:** head and trunk are the commits the result describes: the
// draft's changes and both snapshots were read at the same pair, so the
// caller can pin a publish to them.
// **On error:** an unknown draft, a git failure, or a draft or trunk that
// kept moving for maxReadAttempts reads.
func (s *server) checkDraft(ctx context.Context, draft string, overlay map[string]string, removed []string) (draftCheck, error) {
	t, err := s.readTrees(ctx, draft)
	if err != nil {
		return draftCheck{}, err
	}
	return s.checkTrees(ctx, t, overlay, removed)
}

// checkTrees is checkDraft for trees already read.
func (s *server) checkTrees(ctx context.Context, t draftTrees, overlay map[string]string, removed []string) (draftCheck, error) {
	seeds := map[string]bool{}
	changed := make([]string, 0, len(t.changes.Files))
	var legacy []string
	for _, f := range t.changes.Files {
		if isArchived(f.Path) {
			continue // the archive is no page, and changes none
		}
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
	after := validate.DraftView(t.trunk, t.tree, changed, overlay, removed)
	res := validate.Validate(validate.NewView(t.trunk, nil, nil), after, list)
	if err := s.checkSigned(ctx, &res, t.tree, overlay); err != nil {
		return draftCheck{}, err
	}
	if err := s.checkData(ctx, &res, t.trunk, t.tree, changed, overlay, removed); err != nil {
		return draftCheck{}, err
	}
	return draftCheck{head: t.changes.Head, trunk: t.changes.Trunk, result: res, legacy: legacy, trees: t}, nil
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
	// Unsigned are the pages that stop the publish for want of signatures.
	Unsigned []unsignedPage `json:"unsigned,omitempty"`
	// Suggestions are the pages that stop the publish with pending suggestions.
	Suggestions []pendingPage `json:"suggestions,omitempty"`
	// ChangeLogs are the guides whose own page should say what changed.
	ChangeLogs []owedLog `json:"change_logs,omitempty"`
	// Unrecorded, on a landed publish, means its signatures could not be
	// recorded as published. The draft is kept until publishing it again has
	// done so. Message says this, and anything else left undone.
	Unrecorded bool   `json:"unrecorded,omitempty"`
	Message    string `json:"message,omitempty"`
}

// draftPublish is wiki.draft.publish, the publish gate (publisher only, by
// its invoke grant).
//
// Request: { draft, message?, statuses?, minor_correction?, skip_change_logs? }. The gate
// validates the draft at its head against trunk (checkDraft) and refuses when
// publishing would add any new error. It then requires every signature the
// draft's changes need (signaturesGate), a page that loses its signers or is
// deleted included (sign.WhoMustSign), on what will actually reach trunk, and
// writes them to the pages' `signed:` keys in a commit to the draft. Last it
// calls git.publish pinned to the two commits it looked at (expect_head,
// expect_trunk), so no later save or publish slips in. When trunk moved in
// between it starts again, at most maxPublishAttempts times in all.
//
// minor_correction publishes pages short of signatures with the ones the
// published page has, under the rules of sign.MinorCorrection. Pages that are
// fully signed use their new signatures all the same.
//
// Answers: a landed publish is {ok: true, status: "published", draft, commit,
// unrecorded?, message?}. With statuses: true every refusal is data too:
// {status: "invalid", new_errors, diagnostics, counts}, {status: "unsigned",
// unsigned: [{path, reason, message, missing, any_of?, correction?}]}, {status: "moved",
// head} (a save landed after validation; review it and publish again),
// {status: "change_log", change_logs: [{guide, title, page, pages}], message} (see
// changeLogGate; skip_change_logs publishes all the same),
// {status: "unresolved", suggestions: [{path, count, unreadable?}], message},
// {status: "trunk_moved", trunk}, or {status: "conflict", trunk, files: [{path,
// base_version, draft_version, trunk_version}]}. Without it (clients that
// predate statuses) each refusal is an error naming what to fix, so it is
// never taken for a publish. The draft is kept on every refusal. It may by then
// hold commits of the gate's own: trunk merged in, or `signed:` keys.
//
// A draft with a pending suggestion on any page is refused before anything else
// is done, because publishing deletes the draft and the suggestion with it. That
// includes a page the draft no longer has or changes. It is looked at once more
// at the very end, with this process's review writes held. Open comments do not
// stop a publish; they go with the draft.
//
// Before git.publish, the PDF of each controlled page of the default language
// that changes is added to the draft under pdf/ (see pdf_archive.go). A PDF that
// cannot be drawn, or a draft that changes or deletes a published one, is
// {status: "invalid", message}.
//
// A publish that stopped part way, wherever, is finished by publishing again.
//
// **Requires:** draft non-blank; the git backend.
// **Ensures:** trunk changes only through git.publish with expect_head set to
// a draft commit whose publish result had no new errors and every signature it
// needed, or an allowed correction.
// **On error:** a malformed request, an unknown draft, a git or record failure,
// or a push that did not land.
func (s *server) draftPublish(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft           string `json:"draft"`
		Message         string `json:"message"`
		Statuses        bool   `json:"statuses"`
		MinorCorrection bool   `json:"minor_correction"`
		SkipChangeLogs  bool   `json:"skip_change_logs"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	if _, err := s.publisher(); err != nil {
		return nil, err
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	run := publishRun{draft: draft, message: strings.TrimSpace(req.Message), minor: req.MinorCorrection, skipLogs: req.SkipChangeLogs}
	out, err := s.publishGate(ctx, run)
	if err != nil {
		return nil, err
	}
	if out.Status != statusPublished && !req.Statuses {
		return nil, publishRefusal(out)
	}
	return json.Marshal(out)
}

// publishGate validates and publishes; see draftPublish, and sign_gate.go for
// how signatures are checked and written.
//
// A draft's legacy comments file is moved into its details first (see
// moveLegacyComments), so a draft holding only that file still publishes and
// the file never reaches trunk. A draft that still adds or changes any other
// path under _drafts/ is refused (NOT_ALLOWED, with or without statuses).
//
// Publishes of one draft take turns within this process.
func (s *server) publishGate(ctx context.Context, run publishRun) (publishOutcome, error) {
	defer s.signs.lock(run.draft, "\x00publish")()
	return s.publishLocked(ctx, run)
}

// publishLocked is publishGate for a caller that holds the draft's turn.
func (s *server) publishLocked(ctx context.Context, run publishRun) (publishOutcome, error) {
	draft := run.draft
	if out, err := s.suggestionsGate(ctx, draft); err != nil {
		return publishOutcome{}, fmt.Errorf("wiki: publish draft %s: %w", draft, err)
	} else if out != nil {
		return *out, nil
	}
	rec, commit, err := s.settlePublish(ctx, draft)
	if err != nil {
		return publishOutcome{}, err
	}
	if rec != nil {
		out, err := s.whenSettled(ctx, draft, func() (*publishOutcome, error) {
			out := s.landed(ctx, draft, rec, commit)
			return &out, nil
		})
		if err != nil {
			return publishOutcome{}, fmt.Errorf("wiki: publish draft %s: %w", draft, err)
		}
		return *out, nil
	}
	if err := s.moveLegacyComments(ctx, draft); err != nil {
		return publishOutcome{}, fmt.Errorf("wiki: publish draft %s: %w", draft, err)
	}
	date := time.Now().UTC().Format(time.DateOnly) // the day this publish's PDFs are named after
	attempt := 1
	for range maxPublishPasses {
		chk, err := s.checkDraft(ctx, draft, nil, nil)
		if err != nil {
			return publishOutcome{}, err
		}
		if run.head != "" && chk.head != run.head {
			return publishOutcome{Status: statusMoved, Draft: draft, Head: chk.head}, nil
		}
		if len(chk.legacy) > 0 {
			return publishOutcome{}, plugin.Refusef(plugin.CodeNotAllowed,
				"wiki: publish %s refused: the draft holds %s, and nothing under %s may reach the published pages; "+
					"a publisher can discard the draft", draft, strings.Join(chk.legacy, ", "), legacyDraftsDir)
		}
		if outside := chk.trees.changes.Outside; len(outside) > 0 {
			// Nobody is shown these, so nobody can have checked them.
			return publishOutcome{Status: statusInvalid, Draft: draft, Head: chk.head, Trunk: chk.trunk,
				Message: "The draft also changes " + strings.Join(outside, ", ") +
					", outside the wiki's folder of the repository. Take that out of the draft with git, or merge the draft there."}, nil
		}
		if pages := archivePages(chk.trees); len(pages) > 0 {
			return publishOutcome{Status: statusInvalid, Draft: draft, Head: chk.head, Trunk: chk.trunk,
				Message: "The draft adds or changes " + strings.Join(pages, ", ") +
					" under " + pdfDir + "/, which holds archived PDFs and no pages."}, nil
		}
		if touched := archiveTouched(chk.trees); len(touched) > 0 {
			return publishOutcome{Status: statusInvalid, Draft: draft, Head: chk.head, Trunk: chk.trunk,
				Message: "The draft changes or deletes " + strings.Join(touched, ", ") +
					" in the page archive, which never changes."}, nil
		}
		if chk.result.Counts.NewErrors > 0 {
			return publishOutcome{
				Status: statusInvalid, Draft: draft, Head: chk.head, Trunk: chk.trunk,
				NewErrors: newErrors(chk.result), Diagnostics: chk.result.Files, Counts: &chk.result.Counts,
			}, nil
		}
		if out, err := s.changeLogGate(ctx, run, chk); out != nil || err != nil {
			return *cmp.Or(out, &publishOutcome{}), err
		}
		out, again, rows, err := s.signaturesGate(ctx, &run, chk.trees)
		if err != nil {
			return publishOutcome{}, err
		}
		if out == nil && !again {
			// The PDFs of the published pages travel with the publish: a commit
			// of their own, and another pass to publish pinned to it.
			if out, again, err = s.archiveGate(ctx, &run, chk.trees, date); err != nil {
				return publishOutcome{}, err
			}
		}
		if out == nil && !again {
			out, err = s.whenSettled(ctx, draft, func() (*publishOutcome, error) { return s.publishOnce(ctx, run, chk, rows) })
			if err != nil {
				return publishOutcome{}, err
			}
		}
		if out == nil {
			continue
		}
		if out.Status != statusTrunkMoved || attempt == maxPublishAttempts {
			return *out, nil
		}
		attempt++
	}
	return publishOutcome{}, fmt.Errorf("wiki: publish %s: the draft kept changing; publish again; the draft was kept", draft)
}

// publishOnce publishes the draft at the commits chk looked at.
//
// With rows to record, they are planned in the draft's details first and the
// draft is kept until they are recorded (see publish_record.go). A publish whose
// reply was lost is looked up before it is called a failure.
func (s *server) publishOnce(ctx context.Context, run publishRun, chk draftCheck, rows []signRow) (*publishOutcome, error) {
	draft := run.draft
	publisher, err := s.publisher()
	if err != nil {
		return nil, err
	}
	var rec *publishRecord
	if len(rows) > 0 {
		plan, err := s.planRecord(ctx, draft, chk.head, rows)
		if err != nil {
			return nil, fmt.Errorf("wiki: publish draft %s: nothing was published: %w", draft, err)
		}
		rec = &plan
	}
	res, err := publisher.Publish(ctx, backend.PublishRequest{
		Draft: draft, ExpectHead: chk.head, ExpectTrunk: chk.trunk, Message: publishMessage(run.message, rows), KeepDraft: rec != nil,
	})
	if err != nil {
		if rec != nil {
			if ch, cerr := s.changes(ctx, draft); cerr == nil && ch.Base == chk.head {
				out := s.landed(ctx, draft, rec, ch.Trunk)
				return &out, nil
			}
		}
		return nil, fmt.Errorf("wiki: publish draft %s: %w", draft, err)
	}
	switch res.Status {
	case backend.PublishPublished:
		out := s.landed(ctx, draft, rec, res.Commit)
		return &out, nil
	case backend.PublishTrunkMoved:
		return &publishOutcome{Status: statusTrunkMoved, Draft: draft, Trunk: res.Trunk}, nil
	case backend.PublishMoved:
		return &publishOutcome{Status: statusMoved, Draft: draft, Head: res.Head}, nil
	default: // conflict; Publish answers no other status
		return &publishOutcome{Status: statusConflict, Draft: draft, Trunk: res.Trunk, Files: res.Files}, nil
	}
}

// landed finishes a publish that reached trunk: the record, if it has one, and
// the served pages. It runs to the end even if the caller has gone away.
func (s *server) landed(ctx context.Context, draft string, rec *publishRecord, commit string) publishOutcome {
	out := publishOutcome{Status: statusPublished, Draft: draft, OK: true, Commit: commit}
	if rec != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTime)
		defer cancel()
		out = s.finishPublish(ctx, draft, *rec, commit)
	}
	if err := s.reload(); err != nil {
		log.Printf("wiki: reload after publish %s: %v", draft, err)
	}
	s.announce(draft, "", nil)
	return out
}

// publishMessage is the merge commit's message: the publisher's, with the pages
// of a minor correction named, or "" to let the git plugin choose.
func publishMessage(message string, rows []signRow) string {
	var pages []string
	for _, r := range rows {
		if r.Kind == sign.KindCorrected {
			pages = append(pages, r.PagePath)
		}
	}
	if len(pages) == 0 {
		return message
	}
	if message == "" {
		message = "Minor correction"
	}
	return message + "\n\nMinor correction, published with the signatures the pages already had:\n- " + strings.Join(pages, "\n- ")
}

// publishRefusal is the error a client that predates statuses gets for a
// refused publish.
func publishRefusal(out publishOutcome) error {
	switch out.Status {
	case statusInvalid:
		if len(out.NewErrors) == 0 && out.Message != "" { // the page archive's refusals
			return plugin.Refusef(plugin.CodeNotAllowed, "wiki: publish %s refused: %s", out.Draft, out.Message)
		}
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: publish %s refused: %s; fix them in the draft and publish again",
			out.Draft, describeNewErrors(out.NewErrors))
	case statusChangeLog:
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: publish %s refused: %s", out.Draft, out.Message)
	case statusUnsigned:
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: publish %s refused: %s", out.Draft, describeUnsigned(out.Unsigned))
	case statusUnresolved:
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: publish %s refused: %s; accept or decline them and publish again", out.Draft, out.Message)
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
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	d, err := s.detailsOf(ctx, draft)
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

// discard deletes a draft. One whose publish landed and is not recorded yet is
// recorded first, because the draft holds the only note of what to record.
func (s *server) discard(ctx context.Context, draft string) ([]byte, error) {
	drafter, err := s.drafter()
	if err != nil {
		return nil, err
	}
	if _, err := s.draftFiles(); err == nil {
		defer s.signs.lock(draft, "\x00publish")()
		rec, commit, err := s.settlePublish(ctx, draft)
		if err == nil && rec != nil {
			if err = s.recordPublish(ctx, *rec, commit); err != nil {
				err = fmt.Errorf("%w: %w", errUnrecorded, err)
			}
		}
		if errors.Is(err, errUnrecorded) {
			return nil, fmt.Errorf("wiki: discard draft %s: it is published, and %w; publish it again to finish, then it is deleted", draft, err)
		}
		if err != nil {
			log.Printf("wiki: discard draft %s: %v", draft, err) // the discard itself says what is wrong
		}
	}
	if err := drafter.DiscardDraft(ctx, draft); err != nil {
		return nil, fmt.Errorf("wiki: discard draft %s: %w", draft, err)
	}
	s.announce(draft, "", nil)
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
