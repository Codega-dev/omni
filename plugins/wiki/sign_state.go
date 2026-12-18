package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// Electronic signatures: what a draft needs signed and who has signed it. The
// rules themselves are internal/sign; here they meet the draft, its details
// and the rows of WikiSignatures.
//
// Nothing about who has signed is stored. It is worked out from three things
// read each time: the draft's pages at one commit (who must sign, and the
// fingerprint of what they would sign), the draft's request for signatures,
// and the rows recorded under that request. So a save, an image swap or a
// withdrawal changes the answer with nothing to keep in step.
//
// **invariant:** a signature counts only for the fingerprint it was made for.
// A row recorded while the draft moved is therefore still true, and simply
// does not count for the new page.
// **invariant:** rows are joined to a draft by its request id, never by its
// name alone: a draft name is used again once the draft is gone, and an old
// draft's signatures must not count in the new one.

// signing is what the signature handlers need besides the repository. store is
// nil on the server backend, which has no drafts.
type signing struct {
	store  signStore
	people accounts
	mail   mailer
	scope  sign.Scope
	// repo is the configured name of the repository, recorded on every row and
	// never used to find one.
	repo string

	// locks keep one person's requests on one draft in turn, so a double click
	// signs once. The table's unique constraint holds the same between
	// processes.
	locks [64]sync.Mutex
	// noSigners are the versions of pages known to ask for nobody, so a draft
	// of many pages is read once.
	noSignersMu sync.Mutex
	noSigners   map[string]bool
}

// maxNoSigners bounds the noSigners cache; a full one starts again.
const maxNoSigners = 50000

// lock holds one person's turn on one draft until the returned func runs.
func (g *signing) lock(draft, userID string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(draft + "\x00" + userID))
	m := &g.locks[h.Sum32()%uint32(len(g.locks))]
	m.Lock()
	return m.Unlock
}

// signRequestFile holds a draft's request for signatures on its details
// branch, outside the draft's own tree.
const signRequestFile = "signatures.json"

// The statuses of a signRequest.
const (
	signRequested   = "requested"
	signUnrequested = "unrequested"
)

// signRequest is a draft's signatures.json: whether it is open for signing,
// who asked and when. The zero value is a draft nobody has asked for yet.
type signRequest struct {
	Schema int `json:"schema"`
	// ID names the draft's signing from its first request until the draft is
	// gone. Every row carries it. Taking the request back keeps it, so
	// signatures already given still count if signatures are asked for again.
	ID     string `json:"id"`
	Status string `json:"status"`
	// By (an email, else a user id) and At are who last set Status, and when.
	By string `json:"by"`
	At string `json:"at"`
	// Sent is when each signer was last emailed, by address.
	Sent map[string]string `json:"sent,omitempty"`
}

func (r signRequest) open() bool { return r.Status == signRequested }

// parseSignRequest reads a draft's request from its details.
//
// **On a file that is not JSON:** an error, never "nobody asked".
func parseSignRequest(st backend.MetaState) (signRequest, error) {
	var r signRequest
	raw, ok := st.Files[signRequestFile]
	if !ok {
		return r, nil
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("wiki: the draft's request for signatures cannot be read: %w", err)
	}
	return r, nil
}

// How a draft changes a page (signPage.Change), beyond git's A and M.
const changedImage = "image"

// signPage is one page a draft changes, with who must sign it and who has.
type signPage struct {
	Path string
	// Change is A, M or changedImage: the draft changes an image the page
	// shows and not the page itself.
	Change      string
	Requirement sign.Requirement
	// Source, Version (the page's own version key) and Fingerprint are read
	// only for a page that needs signatures or whose requirement cannot be
	// read. Fingerprint is "" when it cannot be made, and Problem says why;
	// nobody can sign the page then and no signature counts.
	Source      []byte
	Version     string
	Fingerprint string
	Problem     string
	State       sign.State
}

// draftSigns is a draft's signatures, all read at one commit of the draft.
type draftSigns struct {
	draft, head, trunk string
	request            signRequest
	// pages are the pages the draft changes that can be signed at all, sorted
	// by path, whether or not they need signatures.
	pages []signPage
	// rows are the rows recorded under the request, without those of a batch
	// that is not whole; taken counts every row, whole batch or not.
	rows  []signRow
	taken []signRow
	// unavailable: the server has no WikiSignatures table, so nobody has
	// signed and nobody can.
	unavailable bool
}

// page is the page at path, nil when the draft does not change one there.
func (d *draftSigns) page(path string) *signPage {
	for i := range d.pages {
		if d.pages[i].Path == path {
			return &d.pages[i]
		}
	}
	return nil
}

// satisfied reports whether every page has the signatures it needs. A page
// whose requirement cannot be read is never satisfied.
func (d *draftSigns) satisfied() bool {
	for _, p := range d.pages {
		if !p.State.Satisfied {
			return false
		}
	}
	return true
}

// missing is every signer with no counting signature on some page, sorted.
func (d *draftSigns) missing() []string {
	var out []string
	for _, p := range d.pages {
		out = append(out, p.State.Missing...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// rowByID is the counted row with this id.
func (d *draftSigns) rowByID(id string) signRow {
	for _, r := range d.rows {
		if r.ID == id {
			return r
		}
	}
	return signRow{}
}

// signedBy is the counting signature userID made on p, nil for none.
func (d *draftSigns) signedBy(p *signPage, userID string) *signRow {
	for _, e := range p.State.Counting {
		if r := d.rowByID(e.ID); userID != "" && r.UserID == userID {
			return &r
		}
	}
	return nil
}

// nextSeq is the number the person's next row for the page takes: one more
// than any row so far, including rows of a batch that is not whole.
func (d *draftSigns) nextSeq(path, email string) int {
	n := 0
	for _, r := range d.taken {
		if r.PagePath == path && r.Email == email {
			n = max(n, r.Seq)
		}
	}
	return n + 1
}

// loadSigns reads a draft's signatures.
//
// The pages are the ones that a publish of the draft would bring with a
// difference a signature covers: every page it adds or changes, and every page
// showing an image it adds, changes or removes. Pages outside the signed
// languages (sign.Scope) and deleted pages are left out.
//
// **Requires:** s.gate and s.val are set.
// **Ensures:** every page, requirement and fingerprint is read from one
// snapshot of the draft, at head; rows hold everything recorded under the
// draft's request when they were read. A missing table is an answer
// (unavailable), so the pages and what they need are still known.
// **On error:** an unknown draft, a git or record failure, details that cannot
// be read, or a draft that kept moving for maxReadAttempts reads.
func (s *server) loadSigns(ctx context.Context, draft string) (*draftSigns, error) {
	ch, trunk, tree, err := s.signTrees(ctx, draft)
	if err != nil {
		return nil, err
	}
	d := &draftSigns{draft: draft, head: ch.Head, trunk: ch.Trunk}
	changed := signablePages(ch, trunk, tree)
	for _, path := range slices.Sorted(maps.Keys(changed)) {
		if !s.signs.scope.Covers(path) {
			continue
		}
		p, err := s.readSignPage(ctx, tree, path)
		if err != nil {
			return nil, err
		}
		p.Change = changed[path]
		d.pages = append(d.pages, p)
	}
	st, err := s.gate.ReadMeta(ctx, draft)
	if err != nil {
		return nil, fmt.Errorf("wiki: details of draft %s: %w", draft, err)
	}
	if d.request, err = parseSignRequest(st); err != nil {
		return nil, err
	}
	if err := s.readSignRows(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

// readSignRows fills in d's rows and works out each page's State from them, or
// records that there is nowhere to keep them.
func (s *server) readSignRows(ctx context.Context, d *draftSigns) error {
	defer d.derive()
	if s.signs.store == nil {
		d.unavailable = true
		return nil
	}
	id := d.request.ID
	if id == "" {
		// Nobody has asked, so nothing can have been recorded; the read only
		// learns whether the table is there.
		id = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.signs.store.Request(ctx, id)
	if errors.Is(err, errSignaturesUnavailable) {
		d.unavailable = true
		return nil
	}
	if err != nil {
		return err
	}
	d.taken, d.rows = rows, wholeBatches(rows)
	return nil
}

// derive works out every page's State from the rows.
func (d *draftSigns) derive() {
	events := map[string][]sign.Event{}
	for _, r := range d.rows {
		events[r.PagePath] = append(events[r.PagePath], r.event())
	}
	for i := range d.pages {
		p := &d.pages[i]
		p.State = sign.Derive(p.Requirement, p.Fingerprint, events[p.Path])
	}
}

// signTrees reads a draft's changes and both trees at the same two commits.
func (s *server) signTrees(ctx context.Context, draft string) (backend.Changes, *validate.Snapshot, *validate.Snapshot, error) {
	for range maxReadAttempts {
		ch, err := s.gate.Changes(ctx, draft)
		if err != nil {
			return ch, nil, nil, fmt.Errorf("wiki: changes of draft %s: %w", draft, err)
		}
		trunk, err := s.val.Snapshot(ctx, "")
		if err != nil {
			return ch, nil, nil, fmt.Errorf("wiki: read the published pages: %w", err)
		}
		tree, err := s.val.Snapshot(ctx, draft)
		if err != nil {
			return ch, nil, nil, fmt.Errorf("wiki: read draft %s: %w", draft, err)
		}
		if trunk.Head == ch.Trunk && tree.Head == ch.Head {
			return ch, trunk, tree, nil
		}
	}
	return backend.Changes{}, nil, nil, fmt.Errorf("wiki: draft %s or the published pages kept changing while being read; try again", draft)
}

// signablePages maps each page the draft changes to how (signPage.Change). A
// page shown with an image the draft changes is one: the signature covers the
// images, so replacing one under an approved page needs approval again. Both
// trees are asked who shows an image, because a removed one is shown only in
// the published tree.
func signablePages(ch backend.Changes, trunk, tree *validate.Snapshot) map[string]string {
	files := tree.Files()
	out := map[string]string{}
	views := []*validate.View{validate.NewView(tree, nil, nil), validate.NewView(trunk, nil, nil)}
	for _, f := range visibleChanges(ch) {
		if strings.HasSuffix(f.Path, ".md") {
			if f.Status != "D" {
				out[f.Path] = f.Status
			}
			continue
		}
		for _, v := range views {
			for _, ref := range v.InboundAll(f.Path) {
				if _, has := files[ref.From]; ref.Img && has && out[ref.From] == "" {
					out[ref.From] = changedImage
				}
			}
		}
	}
	return out
}

// readSignPage reads what the page needs and what a signature would cover.
func (s *server) readSignPage(ctx context.Context, tree *validate.Snapshot, path string) (signPage, error) {
	files := tree.Files()
	blob, ok := files[path]
	if !ok {
		return signPage{}, fmt.Errorf("wiki: draft %s lists %s, which it does not hold", tree.Worktree, path)
	}
	p := signPage{Path: path, Requirement: sign.Requirement{Status: sign.None}}
	if s.signs.asksNobody(blob) {
		return p, nil
	}
	raw, err := s.src.ReadVersion(ctx, blob)
	if err != nil {
		return signPage{}, fmt.Errorf("wiki: read %s of draft %s: %w", path, tree.Worktree, err)
	}
	if p.Requirement = sign.ParseRequirement(raw); p.Requirement.Status == sign.None {
		s.signs.rememberNobody(blob)
		return p, nil
	}
	p.Source = raw
	if parsed, err := wikitree.ParsePage(path, raw); err == nil {
		p.Version = parsed.Meta.Version
	}
	p.Fingerprint, err = sign.Fingerprint(path, raw, func(f string) (string, bool) { b, ok := files[f]; return b, ok })
	var missing *sign.MissingImageError
	switch {
	case errors.As(err, &missing):
		p.Problem = fmt.Sprintf("it shows %s, which doesn't exist", missing.Target)
	case err != nil:
		return signPage{}, fmt.Errorf("wiki: fingerprint %s: %w", path, err)
	}
	return p, nil
}

func (g *signing) asksNobody(blob string) bool {
	g.noSignersMu.Lock()
	defer g.noSignersMu.Unlock()
	return g.noSigners[blob]
}

func (g *signing) rememberNobody(blob string) {
	g.noSignersMu.Lock()
	defer g.noSignersMu.Unlock()
	if g.noSigners == nil || len(g.noSigners) >= maxNoSigners {
		g.noSigners = map[string]bool{}
	}
	g.noSigners[blob] = true
}

// signerOut is one person's signature, as the handlers answer it.
type signerOut struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Meaning     string `json:"meaning,omitempty"`
	At          string `json:"at"`
	Fingerprint string `json:"fingerprint"`
	// Reason is why it no longer counts; empty when it does.
	Reason sign.Reason `json:"reason,omitempty"`
}

func signerOf(e sign.Event, why sign.Reason) signerOut {
	return signerOut{ID: e.ID, Email: e.Email, Name: e.Name, Title: e.Title, Meaning: e.Meaning,
		At: e.At.UTC().Format(time.RFC3339), Fingerprint: e.Fingerprint, Reason: why}
}

// signPageOut is one page of wiki.signatures.state.
type signPageOut struct {
	Path        string      `json:"path"`
	Change      string      `json:"change"`
	Requirement string      `json:"requirement"`
	Why         string      `json:"why,omitempty"`
	Signers     []string    `json:"signers"`
	Fingerprint string      `json:"fingerprint"`
	Problem     string      `json:"problem,omitempty"`
	Signed      []signerOut `json:"signed"`
	Missing     []string    `json:"missing"`
	Stale       []signerOut `json:"stale"`
	Satisfied   bool        `json:"satisfied"`
	CanSign     bool        `json:"can_sign"`
}

// signState is wiki.signatures.state's answer.
type signState struct {
	Available   bool          `json:"available"`
	Message     string        `json:"message,omitempty"`
	Draft       string        `json:"draft"`
	Head        string        `json:"head"`
	Requested   bool          `json:"requested"`
	RequestedBy string        `json:"requested_by,omitempty"`
	RequestedAt string        `json:"requested_at,omitempty"`
	Satisfied   bool          `json:"satisfied"`
	CanSign     bool          `json:"can_sign"`
	LastTitle   string        `json:"last_title"`
	Pages       []signPageOut `json:"pages"`
}

// signaturesState is wiki.signatures.state.
//
// Request: { draft }. Answer: { available, message?, draft, head, requested,
// requested_by?, requested_at?, satisfied, can_sign, last_title, pages }. Each
// page the draft changes that needs signatures, cannot be read, or was signed:
// { path, change (A | M | image), requirement (required | unknown | none),
// why?, signers, fingerprint, problem?, signed, missing, stale, satisfied,
// can_sign }. signed are the signatures that count; stale the ones that no
// longer do, with a reason (page_changed, withdrawn, no_longer_required).
// fingerprint is what wiki.sign must be sent back. last_title is the title the
// caller last signed with. can_sign is true when the caller is a person the
// page is waiting for, signatures are requested, and signing can work.
//
// **Requires:** draft non-blank and existing; the git backend.
// **Ensures:** with no WikiSignatures table, available is false, message says
// so, nothing can be signed, and what each page needs is still answered.
// **On error:** see loadSigns.
func (s *server) signaturesState(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, err
	}
	if s.gate == nil || s.val == nil {
		return nil, errDraftsNeedGit
	}
	d, err := s.loadSigns(ctx, draft)
	if err != nil {
		return nil, err
	}
	id, _ := plugin.IdentityFromContext(ctx)
	out := signState{
		Available: !d.unavailable, Draft: draft, Head: d.head, Requested: d.request.open(),
		Satisfied: d.satisfied(), Pages: []signPageOut{},
	}
	if out.Requested {
		out.RequestedBy, out.RequestedAt = d.request.By, d.request.At
	}
	if d.unavailable {
		out.Message = strings.TrimPrefix(errSignaturesUnavailable.Error(), "wiki: ")
	} else if id.UserID != "" {
		if out.LastTitle, err = s.signs.store.LastTitle(ctx, id.UserID); err != nil {
			log.Printf("wiki: last signing title of %s: %v", id.UserID, err) // only a prefill
		}
	}
	for i := range d.pages {
		p := &d.pages[i]
		if p.Requirement.Status == sign.None && len(p.State.Stale) == 0 {
			continue
		}
		po := d.pageOut(p)
		po.CanSign = id.Kind == "human" && d.refuse(p, id) == ""
		out.CanSign = out.CanSign || po.CanSign
		out.Pages = append(out.Pages, po)
	}
	return json.Marshal(out)
}

func (d *draftSigns) pageOut(p *signPage) signPageOut {
	out := signPageOut{
		Path: p.Path, Change: p.Change, Requirement: p.Requirement.Status.String(), Why: p.Requirement.Why,
		Signers: append([]string{}, p.Requirement.Signers...), Fingerprint: p.Fingerprint, Problem: p.Problem,
		Signed: []signerOut{}, Missing: append([]string{}, p.State.Missing...), Stale: []signerOut{},
		Satisfied: p.State.Satisfied,
	}
	for _, e := range p.State.Counting {
		out.Signed = append(out.Signed, signerOf(e, ""))
	}
	for _, e := range p.State.Stale {
		out.Stale = append(out.Stale, signerOf(e.Event, e.Reason))
	}
	return out
}

// maxSignHistory is how many rows wiki.signatures.history answers.
const maxSignHistory = 500

// signHistoryRow is one row of wiki.signatures.history.
type signHistoryRow struct {
	signerOut
	Kind        sign.Kind `json:"kind"`
	Draft       string    `json:"draft"`
	Repo        string    `json:"repo,omitempty"`
	PageVersion string    `json:"page_version"`
	DraftCommit string    `json:"draft_commit"`
	TrunkCommit string    `json:"trunk_commit,omitempty"`
	AuthMethod  string    `json:"auth_method,omitempty"`
	AuthTime    string    `json:"auth_time,omitempty"`
	RefersTo    string    `json:"refers_to,omitempty"`
	Comment     string    `json:"comment,omitempty"`
	// Recorded is false for a row left behind by a failure part way through
	// recording several. It never counted as a signature.
	Recorded bool `json:"recorded"`
}

// signaturesHistory is wiki.signatures.history: everything recorded about a
// page, in every draft, newest first.
//
// Request: { path }. Answer: { available, message?, rows, truncated }. A row is
// { id, kind (signed | withdrawn | published | corrected), draft, repo?, email,
// name, title, meaning?, at, fingerprint, page_version, draft_commit,
// trunk_commit?, auth_method?, auth_time?, refers_to?, comment?, recorded }.
// comment is the reason a person gave. truncated is true when there are more
// than maxSignHistory rows. A page that was renamed has its earlier rows under
// its old path.
//
// **Requires:** path a clean repo-relative path; the git backend.
// **On no WikiSignatures table:** available is false and rows is empty.
func (s *server) signaturesHistory(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if err := checkRelPath(req.Path); err != nil {
		return nil, err
	}
	if s.gate == nil {
		return nil, errDraftsNeedGit
	}
	out := struct {
		Available bool             `json:"available"`
		Message   string           `json:"message,omitempty"`
		Rows      []signHistoryRow `json:"rows"`
		Truncated bool             `json:"truncated"`
	}{Available: true, Rows: []signHistoryRow{}}
	rows, whole, err := s.pageRows(ctx, req.Path)
	if errors.Is(err, errSignaturesUnavailable) {
		out.Available, out.Message = false, strings.TrimPrefix(err.Error(), "wiki: ")
		return json.Marshal(out)
	}
	if err != nil {
		return nil, err
	}
	if len(rows) > maxSignHistory {
		rows, out.Truncated = rows[:maxSignHistory], true
	}
	for _, r := range rows {
		h := signHistoryRow{
			signerOut: signerOf(r.event(), ""), Kind: r.Kind, Draft: r.Draft, Repo: r.Repo, PageVersion: r.PageVersion,
			DraftCommit: r.DraftCommit, TrunkCommit: r.TrunkCommit, AuthMethod: r.AuthMethod,
			RefersTo: r.RefersTo, Comment: r.Reason, Recorded: whole[r.ID],
		}
		if r.AuthTime != nil {
			h.AuthTime = r.AuthTime.UTC().Format(time.RFC3339)
		}
		out.Rows = append(out.Rows, h)
	}
	return json.Marshal(out)
}

// pageRows reads a page's newest rows (one more than maxSignHistory, to tell
// whether there are more) and the ids of those whose batch is whole, which
// takes the rest of each batch: its other rows are about other pages.
func (s *server) pageRows(ctx context.Context, path string) ([]signRow, map[string]bool, error) {
	if s.signs.store == nil {
		return nil, nil, errSignaturesUnavailable
	}
	rows, err := s.signs.store.Page(ctx, path, maxSignHistory+1)
	if err != nil {
		return nil, nil, err
	}
	var batches []string
	whole := map[string]bool{}
	for _, r := range rows {
		if r.BatchSize > 1 && !slices.Contains(batches, r.BatchID) {
			batches = append(batches, r.BatchID)
		}
		whole[r.ID] = r.BatchSize <= 1
	}
	all, err := s.signs.store.Batches(ctx, batches)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range wholeBatches(all) {
		whole[r.ID] = true
	}
	return rows, whole, nil
}
