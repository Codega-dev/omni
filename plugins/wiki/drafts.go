package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// Draft details, listing, assignment and comments (decision 3).
//
// A draft's details live on the git plugin's details branch, outside the
// draft's tree, so none of them can reach trunk on publish:
//   - draft.json: {schema, id, creator, created, assignee, name}, written by
//     the git plugin when the draft is made; wiki.draft.assign and
//     wiki.draft.rename rewrite it;
//   - comments.jsonl: one {at, author, text} per line, only ever appended to
//     (the git plugin's append is made under its lock, so two people
//     commenting at once never lose one);
//   - review/<page path>.json: a page's comments on its text and its pending
//     suggestions (review.go).
//
// Comments written before details existed are a JSON array in the draft
// itself, at _drafts/<id>/comments.json. They are merged into comments.jsonl
// and removed from the draft (see mergeLegacyComments), so they never reach
// trunk.

const (
	// commentsFile and draftFile are the details files the wiki owns.
	commentsFile = "comments.jsonl"
	draftFile    = "draft.json"
	// legacyDraftsDir is where the old comments file lived; no path under it
	// may reach trunk.
	legacyDraftsDir = backend.DraftsDir + "/"
	// maxMetaAttempts bounds every read-modify-write of the details branch
	// that is retried when a concurrent writer moves it.
	maxMetaAttempts = 5
	// maxDetailAttempts is the tries of a change to draft.json that is stale:
	// the first and one retry.
	maxDetailAttempts = 2
)

// draftCommentsPath is the legacy comments file inside a draft worktree. It
// is JSON, never .md, so the tree builder never surfaces it as a page.
func draftCommentsPath(draft string) string {
	return legacyDraftsDir + draft + "/comments.json"
}

// legacyComment is one element of the legacy comments file.
type legacyComment struct {
	Datetime string `json:"datetime"`
	Author   string `json:"author"`
	Comment  string `json:"comment"`
}

// commentLine is one comment, as a line of comments.jsonl.
type commentLine struct {
	At     string `json:"at"`
	Author string `json:"author"`
	Text   string `json:"text"`
}

// namedComment is a comment with what to call its author: their display name, else
// what Author holds.
type namedComment struct {
	commentLine
	AuthorName string `json:"author_name"`
}

// commentOut is a comment as wiki.draft.comments answers it: the new field
// names, plus the legacy names (datetime, comment) clients that predate the
// details branch still read.
type commentOut struct {
	namedComment
	Datetime string `json:"datetime"`
	Comment  string `json:"comment"`
}

// draftRow is one draft in wiki.drafts.list, and the head of
// wiki.draft.details.
//
// Errors is the count of new errors a scope-draft validation of the draft
// finds, the number the publish gate would refuse on; 0 means checked and
// clean. When the draft could not be read or checked, Errors is nil (JSON
// null, so an unchecked draft never looks clean) and Error says why: one
// broken draft never fails the list.
type draftRow struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Creator  string `json:"creator"`
	Assignee string `json:"assignee"`
	// CreatorName and AssigneeName are what to call them: the display name of
	// their account, else what Creator and Assignee hold.
	CreatorName  string   `json:"creator_name"`
	AssigneeName string   `json:"assignee_name"`
	Created      string   `json:"created"`
	Updated      string   `json:"updated"`
	Head         string   `json:"head"`
	Pages        []string `json:"pages"`
	Errors       *int     `json:"errors"`
	Pushed       bool     `json:"pushed"`
	Error        string   `json:"error,omitempty"`
	// Signatures says whether the draft waits to be signed. Nil (JSON null)
	// when that could not be read, so an unread draft never looks signed.
	Signatures *rowSigns `json:"signatures"`
	// Review counts the comments and suggestions on the draft's pages. Nil (JSON
	// null) when they could not be read.
	Review *rowReview `json:"review"`
	// Schedule is when the draft is to be published, or why it was not; absent
	// without one.
	Schedule *scheduleOut `json:"schedule,omitempty"`
}

// rowSigns is a draft's signatures in wiki.drafts.list.
type rowSigns struct {
	// Needed: some page in the draft needs signatures.
	Needed bool `json:"needed"`
	// Waiting: the publish gate would refuse the draft as it stands for want of
	// them. It is not an error in the draft and is never counted in errors.
	Waiting bool `json:"waiting"`
	// People is how many different people still have to sign. It can be 0 while
	// Waiting, when who must sign a page cannot be read or only AnyOf is short.
	People int `json:"people"`
	// AnyOf is how many pages wait for one signature that any of several people
	// can give: a signer of a published page whose signers the draft drops, or
	// which it deletes. They are not counted in People.
	AnyOf int `json:"any_of,omitempty"`
}

// checkedDraft is what the list keeps of a draft: the (head, trunk) pair it
// was read at, the new errors found, and the pages that need signatures,
// without their text.
type checkedDraft struct {
	head, trunk string
	errors      int
	signPages   []signPage
}

// requestRef is a draft's request for signatures as last read: the version of
// the details it was read at, and its id.
type requestRef struct{ version, id string }

// draftsList is wiki.drafts.list.
//
// Request: { mine? }. Answer: { drafts: [draftRow] }, sorted by id. With
// mine, only drafts whose creator or assignee is the caller (their email,
// else their user id; case-insensitively).
//
// With rows it answers for the page draft_list.glimmer.go instead: see cardsOf.
//
// Each row's errors comes from checkDraft, the check the publish gate runs,
// cached per draft by the (head, trunk) pair it was computed at, so the list
// and the gate cannot disagree and an unchanged draft costs no validation. A
// trunk move invalidates every row at once.
//
// Each row's signatures come from what wiki.signatures.state reads. Who must
// sign what is cached with the errors, and the draft's request by the version
// of its details; who has signed changes without either, so it is never cached:
// one query reads the rows of every draft listed that needs signatures.
//
// Each row's review is counted from the reviews in the draft's details, cached
// by their version too, so a draft nobody touched costs nothing. One page's
// review that cannot be read is counted as that, and one draft's leaves null.
//
// **Requires:** the git backend.
// **Ensures:** a draft that fails to read or check still has its row, with
// the reason in error and errors null.
// **On error:** a malformed request, no git backend, or the draft listing
// itself failing.
func (s *server) draftsList(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Mine bool `json:"mine"`
		Rows bool `json:"rows"`
		draftWindow
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	infos, err := s.draftRows(ctx)
	if err != nil {
		return nil, fmt.Errorf("wiki: list drafts: %w", err)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	id, _ := plugin.IdentityFromContext(ctx)
	rows := make([]draftRow, 0, len(infos))
	listed := make([]backend.DraftRow, 0, len(infos))
	live := make(map[string]bool, len(infos))
	for _, d := range infos {
		live[d.ID] = true
		if req.Mine && !isMine(d.Details, id) {
			continue
		}
		rows, listed = append(rows, s.rowOf(ctx, d)), append(listed, d)
	}
	s.addSignatures(ctx, rows, listed)
	for i := range rows {
		rows[i].Review = s.reviewOf(ctx, listed[i])
	}
	s.addSchedules(ctx, rows)
	s.nameRows(ctx, rows)
	s.pruneChecks(live)
	if req.Rows {
		return json.Marshal(s.cardsOf(ctx, rows, req.draftWindow))
	}
	return json.Marshal(struct {
		Drafts []draftRow `json:"drafts"`
	}{rows})
}

// isMine reports whether the caller created or is assigned the draft.
func isMine(d backend.DraftDetails, id plugin.Identity) bool {
	return isCreator(d.Creator, id) || isCreator(d.Assignee, id)
}

// baseRow is the part of a row that git.drafts.list answers.
func baseRow(d backend.DraftRow) draftRow {
	name := d.Details.Name
	if name == "" {
		name = d.ID
	}
	return draftRow{
		ID: d.ID, Name: name, Creator: d.Details.Creator, Assignee: d.Details.Assignee,
		Created: d.Details.Created, Updated: d.Updated, Head: d.Head, Pages: []string{}, Pushed: d.Pushed,
	}
}

// rowOf builds a draft's row: its changed pages and error count. A failure is
// recorded on the row, never returned.
func (s *server) rowOf(ctx context.Context, d backend.DraftRow) draftRow {
	row := baseRow(d)
	ch, err := s.changes(ctx, d.ID)
	if err != nil {
		row.Error = fmt.Sprintf("changes: %v", err)
		return row
	}
	row.Head, row.Pages = ch.Head, pagesOf(ch)
	n, err := s.draftErrors(ctx, d.ID, ch)
	if err != nil {
		row.Error = fmt.Sprintf("check: %v", err)
		return row
	}
	row.Head, row.Errors = n.head, &n.errors
	return row
}

// pagesOf is the paths a draft changes, leaving out the legacy comments file,
// which is not a page and is moved out of the draft on its next save.
func pagesOf(ch backend.Changes) []string {
	out := make([]string, 0, len(ch.Files))
	for _, f := range visibleChanges(ch) {
		out = append(out, f.Path)
	}
	sort.Strings(out)
	return out
}

// visibleChanges is ch's changes without anything under _drafts/.
func visibleChanges(ch backend.Changes) []backend.Change {
	out := make([]backend.Change, 0, len(ch.Files))
	for _, f := range ch.Files {
		if !strings.HasPrefix(f.Path, legacyDraftsDir) {
			out = append(out, f)
		}
	}
	return out
}

// draftErrors is draft's count of new errors at the commits in ch: the cached
// count when it was computed at the same (head, trunk), else the result of
// checkDraft, the check the publish gate runs.
//
// **Ensures:** the returned head and trunk are the commits the count
// describes.
// **On error:** whatever checkDraft reports.
func (s *server) draftErrors(ctx context.Context, draft string, ch backend.Changes) (checkedDraft, error) {
	s.checkMu.Lock()
	c, ok := s.checks[draft]
	s.checkMu.Unlock()
	if ok && c.head == ch.Head && c.trunk == ch.Trunk {
		return c, nil
	}
	trees, err := s.readTreesOf(ctx, draft, ch)
	if err != nil {
		return checkedDraft{}, err
	}
	chk, err := s.checkTrees(ctx, trees, nil, nil)
	if err != nil {
		return checkedDraft{}, err
	}
	return s.storeCheck(ctx, draft, chk)
}

// storeCheck caches what the list needs of chk under its (head, trunk).
//
// **On error:** a page whose signers could not be read; nothing is cached.
func (s *server) storeCheck(ctx context.Context, draft string, chk draftCheck) (checkedDraft, error) {
	pages, err := s.readSignPages(ctx, chk.trees)
	if err != nil {
		return checkedDraft{}, err
	}
	c := checkedDraft{head: chk.head, trunk: chk.trunk, errors: chk.result.Counts.NewErrors}
	for _, p := range pages {
		if p.Requirement.Status != sign.None {
			c.signPages = append(c.signPages, signPage{Path: p.Path, Requirement: p.Requirement, Fingerprint: p.Fingerprint})
		}
	}
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	if s.checks == nil {
		s.checks = map[string]checkedDraft{}
	}
	s.checks[draft] = c
	return c, nil
}

// addSignatures fills in the rows' Signatures; drafts are the same drafts, in
// the same order. A row whose draft could not be checked, or whose request
// cannot be read, keeps nil, and so do all that need signatures when the
// records cannot be read.
func (s *server) addSignatures(ctx context.Context, rows []draftRow, drafts []backend.DraftRow) {
	requests := map[int]string{} // row to request id, for the rows that need signatures
	pages := map[int][]signPage{}
	var ids []string
	for i := range rows {
		s.checkMu.Lock()
		c, ok := s.checks[rows[i].ID]
		s.checkMu.Unlock()
		if rows[i].Errors == nil || !ok || c.head != rows[i].Head {
			continue
		}
		if len(c.signPages) == 0 {
			rows[i].Signatures = &rowSigns{}
			continue
		}
		id, err := s.requestID(ctx, drafts[i])
		if err != nil {
			log.Printf("wiki: signatures of draft %s: %v", rows[i].ID, err)
			continue
		}
		requests[i], pages[i] = id, c.signPages
		if id != "" {
			ids = append(ids, id)
		}
	}
	var recorded []signRow
	if len(ids) > 0 && s.signs.store != nil {
		var err error
		recorded, err = s.signs.store.Request(ctx, ids...)
		if err != nil && !errors.Is(err, errSignaturesUnavailable) {
			log.Printf("wiki: signatures of the drafts: %v", err)
			return
		}
		recorded = wholeBatches(recorded)
	}
	for i, id := range requests {
		d := draftSigns{pages: slices.Clone(pages[i])}
		for _, r := range recorded {
			if r.RequestID == id {
				d.rows = append(d.rows, r)
			}
		}
		d.derive()
		rows[i].Signatures = &rowSigns{Needed: true, Waiting: !d.satisfied(), People: len(d.missing()), AnyOf: len(d.groups())}
	}
}

// requestID is the id of a draft's request for signatures, "" when nobody has
// asked. It is read again only when the draft's details have changed.
func (s *server) requestID(ctx context.Context, d backend.DraftRow) (string, error) {
	s.checkMu.Lock()
	r, ok := s.requests[d.ID]
	s.checkMu.Unlock()
	if ok && d.MetaVersion != "" && r.version == d.MetaVersion {
		return r.id, nil
	}
	st, err := s.readMeta(ctx, d.ID, signRequestFile)
	if err != nil {
		return "", err
	}
	req, err := parseSignRequest(st)
	if err != nil {
		return "", err
	}
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	if s.requests == nil {
		s.requests = map[string]requestRef{}
	}
	s.requests[d.ID] = requestRef{version: st.Version, id: req.ID}
	return req.ID, nil
}

// pruneChecks drops what is cached of drafts that no longer exist.
func (s *server) pruneChecks(live map[string]bool) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	for id := range s.checks {
		if !live[id] {
			delete(s.checks, id)
		}
	}
	for id := range s.requests {
		if !live[id] {
			delete(s.requests, id)
		}
	}
	for id := range s.reviews {
		if !live[id] {
			delete(s.reviews, id)
		}
	}
}

// changeOut is one file a draft changes: A, M or D.
type changeOut struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	// Version is the file's version in the draft, "" for one it deletes.
	// OldVersion is the one the draft started from, "" for one it adds.
	// wiki.page reads the text of either.
	Version    string `json:"version"`
	OldVersion string `json:"old_version"`
}

// draftDetailsOut is wiki.draft.details' answer: the row plus what a draft's
// page shows.
//
// CommentsText is the thread as one text block ("author (at): text" per
// line), for views that show it in a single label.
type draftDetailsOut struct {
	draftRow
	Comments     []namedComment `json:"comments"`
	CommentsText string         `json:"comments_text"`
	Changes      []changeOut    `json:"changes"`
	// ReviewPages are the pages with open comments or pending suggestions.
	ReviewPages []reviewPage          `json:"review_pages"`
	Diagnostics []validate.FileResult `json:"diagnostics"`
	// ChangeLogs are the guides that a publish would ask about (changeLogGate).
	ChangeLogs []owedLog `json:"change_logs,omitempty"`
}

// draftDetails is wiki.draft.details.
//
// Request: { draft }. Answer: the draft's row (see draftsList), plus
// comments, comments_text, changes ([{path, status, version, old_version}],
// A, M or D), review_pages ([{path, comments_open, suggestions}]) and
// diagnostics (the files of the scope-draft validation, as wiki.validate
// answers them). The check is run now, never from the cache, because the
// diagnostics are wanted; its count then warms the cache for the list.
//
// With rows "changes" or "open" it answers one list of the page draft_list.glimmer.go
// instead (changeRows, openRows); "changes" does not check the draft.
//
// **Requires:** draft non-blank and existing; the git backend.
// **Ensures:** a draft that fails to read or check still answers, with the
// reason in error, errors null, empty changes and diagnostics, and its
// comments.
// **On error:** an unknown draft, or the comments failing to read.
func (s *server) draftDetails(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, err
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	var part struct {
		Rows  string  `json:"rows"`
		Front *string `json:"front"` // of the page draft_changes: the page it is opened from
		plugin.Window
	}
	if err := json.Unmarshal(body, &part); err != nil {
		return nil, err
	}
	switch part.Rows {
	case "", rowsOpen:
	case rowsChanges:
		ch, err := s.changes(ctx, draft)
		if err != nil {
			return nil, fmt.Errorf("wiki: draft %s: %w", draft, err)
		}
		return json.Marshal(changeRows(draft, changesOut(ch), s.titled(ctx, draft), part.Window, part.Front, part.Front != nil && s.offered(ctx).Edit))
	default:
		return nil, fmt.Errorf("wiki: unknown rows %q (%s or %s)", part.Rows, rowsChanges, rowsOpen)
	}
	infos, err := s.draftRows(ctx)
	if err != nil {
		return nil, fmt.Errorf("wiki: draft %s: %w", draft, err)
	}
	var info *backend.DraftRow
	for i := range infos {
		if infos[i].ID == draft {
			info = &infos[i]
		}
	}
	if info == nil {
		return nil, fmt.Errorf("wiki: unknown draft %q", draft)
	}
	out := draftDetailsOut{draftRow: baseRow(*info), Changes: []changeOut{}, ReviewPages: []reviewPage{}, Diagnostics: []validate.FileResult{}}
	if ch, err := s.changes(ctx, draft); err != nil {
		out.Error = fmt.Sprintf("changes: %v", err)
	} else {
		out.Head, out.Pages = ch.Head, pagesOf(ch)
		out.Changes = changesOut(ch)
		chk, err := s.checkDraft(ctx, draft, nil, nil)
		var c checkedDraft
		if err == nil {
			c, err = s.storeCheck(ctx, draft, chk)
		}
		if err != nil {
			out.Error = fmt.Sprintf("check: %v", err)
		} else {
			out.Head, out.Errors = c.head, &c.errors
			rows := []draftRow{out.draftRow}
			s.addSignatures(ctx, rows, []backend.DraftRow{*info})
			out.Signatures = rows[0].Signatures
			if chk.result.Files != nil {
				out.Diagnostics = chk.result.Files
			}
			if s.guideChangeLog {
				if out.ChangeLogs, err = s.owedLogs(ctx, chk.trees); err != nil {
					out.Error = fmt.Sprintf("change logs: %v", err)
				}
			}
		}
	}
	if out.Review = s.reviewOf(ctx, *info); out.Review != nil && info.MetaVersion != "" {
		out.ReviewPages = s.openOn(draft)
	}
	if row, err := s.scheduleOf(ctx, draft); err != nil {
		log.Print(err)
	} else {
		out.Schedule = s.scheduleOutOf(ctx, row, out.Head)
	}
	if part.Rows == rowsOpen {
		return json.Marshal(openRows(out, s.signRows(ctx, out), s.titled(ctx, draft), part.Window))
	}
	lines, err := s.readComments(ctx, draft)
	if err != nil {
		return nil, err
	}
	who := []string{out.Creator, out.Assignee}
	for _, c := range lines {
		who = append(who, c.Author)
	}
	names := s.peopleNamed(ctx, who)
	out.name(names)
	out.Comments = namedComments(names, lines)
	out.CommentsText = commentsText(out.Comments)
	return json.Marshal(out)
}

func changesOut(ch backend.Changes) []changeOut {
	out := []changeOut{}
	for _, f := range visibleChanges(ch) {
		out = append(out, changeOut{Path: f.Path, Status: f.Status, Version: f.Version, OldVersion: f.OldVersion})
	}
	return out
}

// namedComments is a thread with what to call each author.
func namedComments(names map[string]string, lines []commentLine) []namedComment {
	out := make([]namedComment, 0, len(lines))
	for _, c := range lines {
		out = append(out, namedComment{commentLine: c, AuthorName: nameOr(names, c.Author)})
	}
	return out
}

// mentionLink is a person mentioned in a comment, in the form omni's ticket
// comments have it: [@Name](user:<id>).
var mentionLink = regexp.MustCompile(`\[(@[^\]\n]*)\]\(user:[0-9A-Fa-f-]{36}\)`)

// commentsText renders a thread as one line per comment, a mention as the name.
func commentsText(cs []namedComment) string {
	var b strings.Builder
	for _, c := range cs {
		fmt.Fprintf(&b, "%s (%s): %s\n", c.AuthorName, c.At, mentionLink.ReplaceAllString(c.Text, "$1"))
	}
	return strings.TrimRight(b.String(), "\n")
}

// draftAssign is wiki.draft.assign.
//
// Request: { draft, assignee } (an email, or "" to unassign). Answer: { ok:
// true }. See setDetail.
//
// **Requires:** draft existing; assignee without a line break, at most 254
// bytes; the git backend.
// **On error:** a malformed request, an unknown draft, details that moved
// twice, or a draft.json that is not JSON.
func (s *server) draftAssign(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft    string `json:"draft"`
		Assignee string `json:"assignee"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	assignee := strings.TrimSpace(req.Assignee)
	if len(assignee) > 254 || strings.ContainsAny(assignee, "\r\n") {
		return nil, errors.New("wiki: assignee must be one line of at most 254 bytes")
	}
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	if err := s.setDetail(ctx, draft, "assignee", assignee); err != nil {
		return nil, fmt.Errorf("wiki: assign draft %s: %w", draft, err)
	}
	return []byte(`{"ok":true}`), nil
}

// setDetail sets one field of a draft's draft.json and announces the draft. It
// is a compare-and-swap put against the details version it read, so a
// concurrent change to the details is never overwritten blind; a stale put
// reads again and tries once more (maxDetailAttempts), then is an error. Every
// other field, known or not, is kept.
//
// **On error:** an unknown draft, details that moved twice, or a draft.json
// that is not JSON.
func (s *server) setDetail(ctx context.Context, draft, field, value string) error {
	for attempt := 1; attempt <= maxDetailAttempts; attempt++ {
		st, err := s.readMeta(ctx, draft, draftFile)
		if err != nil {
			return err
		}
		doc := map[string]any{}
		if raw, ok := st.Files[draftFile]; ok {
			if err := json.Unmarshal(raw, &doc); err != nil {
				return fmt.Errorf("%s is not JSON: %w", draftFile, err)
			}
		} else {
			doc["schema"], doc["id"] = 1, draft
		}
		doc[field] = value
		raw, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		base := st.Version
		res, err := s.writeMeta(ctx, draft, &base, []backend.MetaOp{{Op: backend.MetaPut, Name: draftFile, Content: raw}})
		if err != nil {
			return err
		}
		if res.Status == backend.MetaWritten {
			s.announce(draft, "", nil)
			return nil
		}
	}
	return errors.New("its details changed twice meanwhile; try again")
}

// draftCreate is wiki.draft.create.
//
// Request: { name }. Answer: { id, name }. The draft is made by an empty
// git.commit that carries the caller, so its draft.json records them as
// creator and the draft has a first commit of its own: they can discard it,
// and it shows in the list under their name, before anything is saved to it.
//
// **Requires:** name non-blank; the git backend.
// **On error:** a malformed request, no git backend, or a refused name.
func (s *server) draftCreate(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Name) == "" {
		return nil, fmt.Errorf("wiki: draft name is required")
	}
	drafter, err := s.drafter()
	if err != nil {
		return nil, err
	}
	d, err := drafter.CreateDraft(ctx, strings.TrimSpace(req.Name))
	if err != nil {
		return nil, fmt.Errorf("wiki: create draft: %w", err)
	}
	s.announce(d.ID, "", nil)
	return json.Marshal(struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}{d.ID, d.Name})
}

// draftPages answers the slugs a draft touches: added, removed, or
// content-changed versus the served (default-branch) tree.
func (s *server) draftPages(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Draft) == "" {
		return nil, fmt.Errorf("wiki: draft is required")
	}
	worktree, _, err := s.buildWorktreePages(ctx, strings.TrimSpace(req.Draft))
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	base := s.pages
	s.mu.RUnlock()
	var touched []string
	for slug, p := range worktree {
		b, ok := base[slug]
		if !ok || string(b.Body) != string(p.Body) {
			touched = append(touched, slug)
		}
	}
	for slug := range base {
		if _, ok := worktree[slug]; !ok {
			touched = append(touched, slug)
		}
	}
	return json.Marshal(struct {
		Pages []string `json:"pages"`
	}{touched})
}

// --- comments ----------------------------------------------------------------

// draftComments is wiki.draft.comments.
//
// Request: { draft }. Answer: { comments: [{at, author, author_name, text,
// datetime, comment}] } oldest first (datetime and comment repeat at and text, for
// clients that predate the details branch). The thread is the details
// branch's comments.jsonl plus any comment still in a legacy file in the
// draft, each shown once.
//
// **Requires:** draft non-blank and existing; the git backend.
// **On error:** a malformed request, an unknown draft, or an unreadable or
// malformed legacy file.
func (s *server) draftComments(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, err
	}
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	comments, err := s.readComments(ctx, draft)
	if err != nil {
		return nil, err
	}
	who := make([]string, 0, len(comments))
	for _, c := range comments {
		who = append(who, c.Author)
	}
	out := make([]commentOut, 0, len(comments))
	for _, c := range namedComments(s.peopleNamed(ctx, who), comments) {
		out = append(out, commentOut{namedComment: c, Datetime: c.At, Comment: c.Text})
	}
	return json.Marshal(struct {
		Comments []commentOut `json:"comments"`
	}{out})
}

// draftComment is wiki.draft.comment: one human line on a draft.
//
// Request: { draft, comment }. Answer: { ok: true }. The comment is an append
// to comments.jsonl on the draft's details branch, made by the git plugin
// under its lock with no base, so two people commenting at once both land.
//
// **Requires:** draft and comment non-blank; the git backend.
// **On error:** a malformed request, an unknown draft, or a git failure; the
// comment was then not saved.
func (s *server) draftComment(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft   string `json:"draft"`
		Comment string `json:"comment"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, fmt.Errorf("wiki: draft is required")
	}
	if strings.TrimSpace(req.Comment) == "" {
		return nil, fmt.Errorf("wiki: comment is required")
	}
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	line, err := encodeComments([]commentLine{{
		At: time.Now().UTC().Format(time.RFC3339), Author: commentAuthor(ctx), Text: req.Comment,
	}})
	if err != nil {
		return nil, err
	}
	res, err := s.writeMeta(ctx, draft, nil, []backend.MetaOp{{Op: backend.MetaAppend, Name: commentsFile, Content: line}})
	if err != nil {
		return nil, fmt.Errorf("wiki: write comment: %w", err)
	}
	if res.Status != backend.MetaWritten {
		return nil, fmt.Errorf("wiki: write comment: the git plugin answered %q", res.Status)
	}
	s.announce(draft, "", nil)
	return []byte(`{"ok":true}`), nil
}

// readComments is a draft's whole thread: comments.jsonl plus the legacy
// file's comments not already in it, oldest first.
func (s *server) readComments(ctx context.Context, draft string) ([]commentLine, error) {
	st, err := s.readMeta(ctx, draft, commentsFile)
	if err != nil {
		return nil, fmt.Errorf("wiki: comments of draft %s: %w", draft, err)
	}
	lines := parseComments(st.Files[commentsFile])
	legacy, _, err := s.readLegacyComments(ctx, draft)
	if err != nil {
		return nil, err
	}
	lines = append(lines, missingComments(lines, legacy)...)
	sortComments(lines)
	return lines, nil
}

// parseComments reads comments.jsonl. A line that is not a comment is logged
// and skipped, so one bad line never hides the thread.
func parseComments(raw []byte) []commentLine {
	out := []commentLine{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		text := bytes.TrimSpace(sc.Bytes())
		if len(text) == 0 {
			continue
		}
		var c commentLine
		if err := json.Unmarshal(text, &c); err != nil {
			log.Printf("wiki: skipping a bad line of %s: %v", commentsFile, err)
			continue
		}
		out = append(out, c)
	}
	return out
}

// encodeComments is comments as comments.jsonl lines, each ending in a
// newline.
func encodeComments(cs []commentLine) ([]byte, error) {
	var b bytes.Buffer
	for _, c := range cs {
		line, err := json.Marshal(c)
		if err != nil {
			return nil, fmt.Errorf("wiki: encode comment: %w", err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// sortComments orders a thread oldest first; equal times keep their order.
func sortComments(cs []commentLine) {
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].At < cs[j].At })
}

// missingComments is the comments of legacy that have is lacking, counting
// duplicates: two identical legacy lines need two in have, so a comment
// repeated within one second is never merged into one.
func missingComments(have, legacy []commentLine) []commentLine {
	count := map[commentLine]int{}
	for _, c := range have {
		count[c]++
	}
	var out []commentLine
	for _, c := range legacy {
		if count[c] > 0 {
			count[c]--
			continue
		}
		out = append(out, c)
	}
	return out
}

// --- the legacy comments file ------------------------------------------------

// readLegacyComments reads the comments file inside the draft, if it has one.
// version is the file's version (its blob id) for a compare-and-swap remove;
// "" when the draft has no such file.
//
// **On error:** a legacy file that is not a JSON array of comments. A file
// that cannot be read is taken as absent: the draft has none.
func (s *server) readLegacyComments(ctx context.Context, draft string) (comments []commentLine, version string, err error) {
	if s.gitAt == nil {
		return nil, "", nil
	}
	store, err := s.gitAt(draft)
	if err != nil {
		return nil, "", err
	}
	raw, err := store.Read(ctx, draftCommentsPath(draft))
	if err != nil {
		return nil, "", nil
	}
	var old []legacyComment
	if err := json.Unmarshal(raw, &old); err != nil {
		return nil, "", fmt.Errorf("wiki: the legacy comments file of draft %s is not JSON: %w", draft, err)
	}
	for _, c := range old {
		comments = append(comments, commentLine{At: c.Datetime, Author: c.Author, Text: c.Comment})
	}
	return comments, backend.BlobVersion(raw), nil
}

// mergeLegacyComments copies the draft's legacy comments into comments.jsonl
// on its details branch, and returns the legacy file's version ("" when the
// draft has none), so the caller can remove it in a commit that checks the
// file did not change.
//
// Nothing is lost when two people act at once, because of how the merge is
// ordered and made:
//   - the details branch is written before the file is removed, so a comment
//     is always in at least one place;
//   - only the missing comments are appended to comments.jsonl, with the
//     details version just read as base, so it is a compare-and-swap: a
//     comment appended in between makes the write stale and the merge starts
//     again from the new file. Every byte already there is kept, including a
//     line that is not a comment, which a re-encode would destroy; a file
//     with no final newline first gets one, so the first appended comment is
//     not glued to its last line (readers sort by time);
//   - a comment already in comments.jsonl (counted, see missingComments) is
//     not added again, so two merges at once, or a merge repeated after a
//     refused save, add each comment once.
//
// **Ensures:** every comment of the legacy file is in comments.jsonl exactly
// as many times as in the file, and no existing byte of it changed.
// **On error:** a malformed legacy file, a git failure, or details that kept
// moving for maxMetaAttempts tries; the legacy file is untouched.
func (s *server) mergeLegacyComments(ctx context.Context, draft string) (string, error) {
	legacy, version, err := s.readLegacyComments(ctx, draft)
	if err != nil || version == "" {
		return "", err
	}
	for range maxMetaAttempts {
		st, err := s.readMeta(ctx, draft, commentsFile)
		if err != nil {
			return "", fmt.Errorf("wiki: read the details of draft %s: %w", draft, err)
		}
		existing := st.Files[commentsFile]
		extra := missingComments(parseComments(existing), legacy)
		if len(extra) == 0 {
			return version, nil
		}
		content, err := encodeComments(extra)
		if err != nil {
			return "", err
		}
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			content = append([]byte{'\n'}, content...)
		}
		base := st.Version
		res, err := s.writeMeta(ctx, draft, &base, []backend.MetaOp{{Op: backend.MetaAppend, Name: commentsFile, Content: content}})
		if err != nil {
			return "", fmt.Errorf("wiki: move the comments of draft %s to its details: %w", draft, err)
		}
		if res.Status == backend.MetaWritten {
			return version, nil
		}
	}
	return "", fmt.Errorf("wiki: the details of draft %s kept changing while its comments were moved; try again", draft)
}

// moveLegacyComments merges a draft's legacy comments into its details and
// removes the file from the draft in a commit of its own. It is what publish
// does first, so the file never reaches trunk. A draft with no such file is
// left alone.
//
// The remove checks the file's version, so a file that changed since it was
// read is merged again; a file another request already removed is simply gone.
//
// **Ensures:** on success the draft holds no legacy comments file and its
// details hold every comment the file had.
// **On error:** the errors of mergeLegacyComments, a refused commit, or a
// file that kept changing for maxMetaAttempts tries.
func (s *server) moveLegacyComments(ctx context.Context, draft string) error {
	for range maxMetaAttempts {
		version, err := s.mergeLegacyComments(ctx, draft)
		if err != nil || version == "" {
			return err
		}
		res, err := s.commit(ctx, backend.CommitRequest{
			Worktree: draft,
			Message:  "Move the draft's comments to its details",
			Ops:      []backend.CommitOp{{Op: backend.OpRemove, Path: draftCommentsPath(draft), Base: &version}},
		})
		if err != nil {
			return fmt.Errorf("wiki: remove the comments file of draft %s: %w", draft, err)
		}
		switch res.Status {
		case backend.StatusCommitted:
			s.announce(draft, res.Commit, []string{draftCommentsPath(draft)})
			return nil
		case backend.StatusStale, backend.StatusMoved:
			continue // changed or already removed: read it again
		default:
			return fmt.Errorf("wiki: remove the comments file of draft %s: the git plugin answered %q", draft, res.Status)
		}
	}
	return fmt.Errorf("wiki: the comments file of draft %s kept changing while it was moved; try again", draft)
}

// checkCache is what the drafts list keeps per draft.
type checkCache struct {
	checkMu  sync.Mutex
	checks   map[string]checkedDraft
	requests map[string]requestRef
	reviews  map[string]reviewTally
}
