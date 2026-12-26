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
	"unicode"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

const (
	// signMaxAge is how old the sign-in behind a signature may be.
	signMaxAge = 5 * time.Minute
	// signMeaning is what every signature means (one meaning, no choice).
	signMeaning = "approved"
	// maxSignPages bounds the pages one request signs.
	maxSignPages = 200
	// maxSignTitle and maxSignReason bound the two texts a person gives, in
	// characters.
	maxSignTitle  = 120
	maxSignReason = 500
)

// signRefusal is why the caller cannot sign a page; "" when they can.
type signRefusal string

const (
	// refuseChanged: the page, or an image it shows, is not what the client
	// displayed.
	refuseChanged signRefusal = "changed"
	// refuseNotRequired: the draft does not change the page, the page is not
	// one that is signed, or the caller is not one of those who may sign it.
	refuseNotRequired signRefusal = "not_required"
	// refuseNotRequested: nobody has asked for signatures on the draft.
	refuseNotRequested signRefusal = "not_requested"
	// refuseUndetermined: who must sign the page, or what it shows, cannot be
	// read.
	refuseUndetermined signRefusal = "undetermined"
	// refuseSigned: the caller has signed the page as it is now.
	refuseSigned signRefusal = "signed"
	// refuseUnavailable: there is nowhere to record a signature.
	refuseUnavailable signRefusal = "unavailable"
)

// refuse is why the person id cannot sign page p (nil for a page the draft
// does not change). It does not compare fingerprints: only wiki.sign has the
// one the client displayed.
//
// **invariant:** being named is the only thing that lets anyone sign a page: on
// the draft's copy, or on the published one when the draft keeps none of its
// signers (Requirement.AnyOf). No role does. One of AnyOf may still sign after
// another has.
func (d *draftSigns) refuse(p *signPage, id plugin.Identity) signRefusal {
	switch {
	case p == nil || p.Requirement.Status == sign.None:
		return refuseNotRequired
	case p.Requirement.Status != sign.Required:
		return refuseUndetermined
	case !slices.Contains(slices.Concat(p.Requirement.Signers, p.Requirement.AnyOf), sign.NormaliseEmail(id.Email)):
		return refuseNotRequired
	case d.unavailable:
		return refuseUnavailable
	case !d.request.open():
		return refuseNotRequested
	case p.Fingerprint == "":
		return refuseUndetermined
	case d.signedBy(p, id.UserID) != nil:
		return refuseSigned
	}
	return ""
}

// explain is a refusal in words.
func (r signRefusal) explain(p *signPage) string {
	switch r {
	case refuseChanged:
		return "The page changed since you opened it. Read it again before signing."
	case refuseNotRequired:
		return "This draft doesn't need your signature on this page."
	case refuseNotRequested:
		return "Nobody has asked for signatures on this draft yet."
	case refuseUndetermined:
		if p.Problem != "" {
			return "The page can't be signed: " + p.Problem + "."
		}
		return "Who must sign the page can't be read: " + p.Requirement.Why + "."
	}
	return ""
}

// signedPage is one page of wiki.sign's answer.
type signedPage struct {
	Path        string `json:"path"`
	Fingerprint string `json:"fingerprint"`
	// ID, At and Already describe the signature (status signed). Already is
	// true when an earlier request recorded it.
	ID      string `json:"id,omitempty"`
	At      string `json:"at,omitempty"`
	Already bool   `json:"already,omitempty"`
	// Counts is whether the signature counts for the draft as it is now; always
	// false for a page that was not signed.
	Counts bool `json:"counts"`
	// Reason and Message say why the page could not be signed.
	Reason  signRefusal `json:"reason,omitempty"`
	Message string      `json:"message,omitempty"`
}

// signAnswer is wiki.sign's answer.
type signAnswer struct {
	// Status is "signed", or why nothing was recorded: "changed" when any page
	// changed, else the first failing page's reason.
	Status string `json:"status"`
	Draft  string `json:"draft"`
	// Head is the draft commit the pages were read at.
	Head string `json:"head"`
	// Moved is true when the draft changed while the signature was recorded.
	Moved bool `json:"moved,omitempty"`
	// Pages are every page asked for (signed), or every page that failed.
	Pages []signedPage `json:"pages"`
}

const statusSigned = "signed"

// signPageRequest is one page of wiki.sign: the path and the fingerprint the
// client displayed.
type signPageRequest struct {
	Path        string `json:"path"`
	Fingerprint string `json:"fingerprint"`
}

// signPages is wiki.sign: the caller approves one or more pages of a draft.
//
// Request: { draft, title, pages: [{path, fingerprint}] }. fingerprint is the
// one wiki.signatures.state answered for the page the client displayed. Answer:
// {status: "signed", draft, head, moved?, pages: [{path, fingerprint, id, at,
// already?, counts}]}, or, when any page cannot be signed, {status: changed |
// not_required | not_requested | undetermined, draft, head, pages: [{path,
// fingerprint (the current one), reason, message}]} with the pages that failed
// and nothing recorded for any page.
//
// The call needs a fresh sign-in, which vouches for who and when and not for
// what. What is bound here: every page is read from one snapshot of the draft
// and must need this person's signature and have exactly the fingerprint the
// client sent, so nobody signs something other than what they saw. A page the
// draft deletes is signed the same way: its fingerprint covers the deletion of
// the page as it is published, and can never pass for a signature on a page.
//
// The name and email are the account's, never the request's. The title is the
// request's: one line.
//
// Recording is all or nothing although the server adds rows one at a time:
// every row names its batch and the batch's size, and no row counts until the
// batch is whole (wholeBatches). A repeat records nothing new, because pages
// the caller has already signed as they are now are answered as signed; two
// requests at once take turns (signing.lock), and between processes the second
// one's rows are refused by the table's unique (request, page, email, seq).
//
// A save that lands after the snapshot does not make the rows wrong: they say
// what was signed, and State compares that with the page each time. The answer
// then has moved, with counts read again. So are the counts when the published
// pages changed meanwhile.
//
// **Requires:** a person who signed in again at most signMaxAge ago for this
// call; draft existing; title one line of 1 to maxSignTitle characters; 1 to
// maxSignPages different pages; the git backend.
// **On no fresh sign-in (which is every plugin, service and delegated
// caller):** FRESH_SIGN_IN_REQUIRED, or NOT_ALLOWED for a person whose account
// has no name, so that a client which asks before it has a proof learns that one
// would be wasted. omni uses a proof up before the plugin sees the call, so with
// a proof this refusal comes too late to save it.
// **On an account with no name, or no WikiSignatures table:** NOT_ALLOWED.
// **On a failure to record:** an error; no page counts as signed by it.
func (s *server) signPages(ctx context.Context, body []byte) ([]byte, error) {
	id, err := plugin.RequireFreshSignIn(ctx, signMaxAge)
	if err != nil {
		if who, _ := plugin.IdentityFromContext(ctx); s.nameless(ctx, who) {
			return nil, errNoName
		}
		return nil, err
	}
	var req struct {
		Draft string            `json:"draft"`
		Title string            `json:"title"`
		Pages []signPageRequest `json:"pages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	title, err := signText("title", req.Title, maxSignTitle)
	if err != nil {
		return nil, err
	}
	if title == "" {
		return nil, errors.New("wiki: title is required to sign")
	}
	if err := checkSignPages(req.Pages); err != nil {
		return nil, err
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	if s.signs.people == nil {
		return nil, errNeeds(backend.CapPublish)
	}
	who, err := s.signer(ctx, id)
	if err != nil {
		return nil, err
	}
	if who.Name == "" {
		return nil, errNoName
	}
	defer s.signs.lock(draft, id.UserID)()

	d, err := s.loadSigns(ctx, draft)
	if err != nil {
		return nil, err
	}
	if d.unavailable {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "%v", errSignaturesUnavailable)
	}
	if out := d.refusals(req.Pages, id); len(out.Pages) > 0 {
		return json.Marshal(out)
	}
	signedIn := time.Unix(id.AuthTime, 0).UTC()
	batch := newUUID()
	var rows []signRow
	for _, want := range req.Pages {
		p := d.page(want.Path)
		if d.signedBy(p, id.UserID) != nil {
			continue
		}
		rows = append(rows, signRow{
			Kind: sign.KindSigned, Repo: s.signs.repo, Draft: draft, RequestID: d.request.ID, PagePath: p.Path,
			UserID: id.UserID, Email: who.Email, Seq: d.nextSeq(p.Path, who.Email), Name: who.Name, Title: title,
			Meaning: signMeaning, Fingerprint: p.Fingerprint, PageVersion: p.Version, DraftCommit: d.head,
			AuthMethod: id.AuthMethod, AuthTime: &signedIn, BatchID: batch,
		})
	}
	after, err := s.record(ctx, d, rows)
	if err != nil {
		return nil, err
	}
	out, err := after.signedAnswer(req.Pages, id, batch)
	if err != nil {
		return nil, err
	}
	s.recheckMoved(ctx, &out, d.trunk, id)
	return json.Marshal(out)
}

// recheckMoved looks whether the draft, or trunk, moved since out's pages were
// read, and then says again which of the signatures count. A failure is only
// logged: the signatures are recorded, and an error would say they are not.
func (s *server) recheckMoved(ctx context.Context, out *signAnswer, trunk string, id plugin.Identity) {
	ch, err := s.changes(ctx, out.Draft)
	if err != nil || ch.Head == out.Head && ch.Trunk == trunk {
		if err != nil {
			log.Printf("wiki: draft %s after signing: %v", out.Draft, err)
		}
		return
	}
	out.Moved = ch.Head != out.Head
	d, err := s.loadSigns(ctx, out.Draft)
	if err != nil {
		log.Printf("wiki: draft %s after signing: %v", out.Draft, err)
		return
	}
	for i := range out.Pages {
		p := d.page(out.Pages[i].Path)
		out.Pages[i].Counts = p != nil && d.signedBy(p, id.UserID) != nil
	}
}

// refusals is the answer for a request some page of which cannot be signed;
// it has no pages when all can.
func (d *draftSigns) refusals(pages []signPageRequest, id plugin.Identity) signAnswer {
	out := signAnswer{Draft: d.draft, Head: d.head, Pages: []signedPage{}}
	for _, want := range pages {
		p := d.page(want.Path)
		why := d.refuse(p, id)
		if (why == "" || why == refuseSigned) && want.Fingerprint != p.Fingerprint {
			why = refuseChanged
		}
		if why == "" || why == refuseSigned {
			continue
		}
		fp := ""
		if p != nil {
			fp = p.Fingerprint
		}
		out.Pages = append(out.Pages, signedPage{Path: want.Path, Fingerprint: fp, Reason: why, Message: why.explain(p)})
		if out.Status == "" || why == refuseChanged {
			out.Status = string(why)
		}
	}
	return out
}

// signedAnswer is the answer once every page has the caller's signature.
//
// **On a page without one:** an error. It means another request of the same
// person took the sequence number first, so this one's batch is not whole.
func (d *draftSigns) signedAnswer(pages []signPageRequest, id plugin.Identity, batch string) (signAnswer, error) {
	out := signAnswer{Status: statusSigned, Draft: d.draft, Head: d.head, Pages: []signedPage{}}
	for _, want := range pages {
		r := d.signedBy(d.page(want.Path), id.UserID)
		if r == nil {
			return signAnswer{}, fmt.Errorf("wiki: another request of yours was signing at the same moment, so this one signed nothing new (%s is not signed); look at the draft's signatures and try again", want.Path)
		}
		out.Pages = append(out.Pages, signedPage{Path: want.Path, Fingerprint: r.Fingerprint, ID: r.ID,
			At: r.event().At.UTC().Format(time.RFC3339), Already: r.BatchID != batch, Counts: true})
	}
	return out, nil
}

// record adds rows as one batch and returns d with everything recorded under
// its request now, derived again. d itself is not changed; its pages are the
// ones already read, so what comes back still describes d.head.
//
// **Ensures:** nil error means the rows exist, or another request recorded the
// same person's rows first; the caller looks at the result to see which. No
// rows is allowed and reads nothing.
// **On a failure whose rows turn out to exist (a lost reply):** no error.
// **On any other failure:** an error. Rows that did get added belong to a batch
// that is not whole, so they do not count.
func (s *server) record(ctx context.Context, d *draftSigns, rows []signRow) (*draftSigns, error) {
	if len(rows) == 0 {
		return d, nil
	}
	for i := range rows {
		rows[i].BatchSize = len(rows)
	}
	_, insertErr := s.signs.store.Insert(ctx, rows)
	after := *d
	after.pages = slices.Clone(d.pages)
	if err := s.readSignRows(ctx, &after); err != nil {
		return nil, fmt.Errorf("wiki: whether the signature was recorded could not be read; look at the draft's signatures before trying again: %w", errors.Join(insertErr, err))
	}
	whole := slices.ContainsFunc(after.rows, func(r signRow) bool { return r.BatchID == rows[0].BatchID })
	if insertErr != nil && !whole && !errors.Is(insertErr, errSignConflict) {
		return nil, fmt.Errorf("wiki: nothing was signed: the record could not be written: %w", insertErr)
	}
	return &after, nil
}

// signer is the caller's account, with the email as signatures keep it and the
// name on one line.
//
// **On an account that is not a person's, or whose address is not the one the
// server vouched for:** NOT_ALLOWED.
func (s *server) signer(ctx context.Context, id plugin.Identity) (account, error) {
	a, err := s.signs.people.Account(ctx, id.UserID)
	if err != nil {
		return account{}, err
	}
	a.Email, a.Name = sign.NormaliseEmail(a.Email), a.printedName()
	if a.ID != id.UserID || a.Kind != "human" || a.Email == "" || a.Email != sign.NormaliseEmail(id.Email) {
		return account{}, plugin.Refusef(plugin.CodeNotAllowed, "wiki: only a person can sign, with their own account")
	}
	return a, nil
}

// errNoName refuses a signature of an account without a name.
var errNoName error = &plugin.CodedError{Code: plugin.CodeNotAllowed, Message: "wiki: " + noNameMessage}

const noNameMessage = "your account has no name, and a signature needs one; an administrator can add it"

// printedName is the account's name as signatures print it, on one line; "" for
// none.
func (a account) printedName() string { return strings.Join(strings.Fields(a.Name), " ") }

// nameless reports whether id is a person whose account is known to have no
// name. It is advice, given early: a failure to look is logged and answers false,
// and wiki.sign looks again before it records anything.
func (s *server) nameless(ctx context.Context, id plugin.Identity) bool {
	if id.Kind != "human" || id.UserID == "" || s.signs.people == nil {
		return false
	}
	a, err := s.signs.people.Account(ctx, id.UserID)
	if err != nil {
		log.Printf("wiki: the name of %s: %v", id.UserID, err)
		return false
	}
	return a.printedName() == ""
}

// signText is a text a person gives for the record: trimmed, one line, at most
// limit characters.
func signText(what, text string, limit int) (string, error) {
	text = strings.TrimSpace(text)
	oneLine := !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	})
	if !utf8.ValidString(text) || !oneLine || utf8.RuneCountInString(text) > limit {
		return "", fmt.Errorf("wiki: the %s must be one line of at most %d characters", what, limit)
	}
	return text, nil
}

func checkSignPages(pages []signPageRequest) error {
	if len(pages) == 0 || len(pages) > maxSignPages {
		return fmt.Errorf("wiki: sign between 1 and %d pages at a time", maxSignPages)
	}
	seen := map[string]bool{}
	for _, p := range pages {
		if err := checkRelPath(p.Path); err != nil {
			return err
		}
		if seen[p.Path] {
			return fmt.Errorf("wiki: %s is listed twice", p.Path)
		}
		seen[p.Path] = true
	}
	return nil
}

// signWithdraw is wiki.sign.withdraw: the caller takes back their own
// signature on a page.
//
// Request: { draft, page, reason? }. Answer: { status: "withdrawn", draft,
// page, already? }. The signature's row stays and a withdrawn row that refers
// to it is added. It needs no fresh sign-in, and works whether or not
// signatures are still requested and whether or not the page has changed since.
// A signature already withdrawn answers the same with already: true.
//
// The signature is found by account, so a person whose address changed can
// still withdraw what they signed; the row keeps the address it was made with.
//
// **Requires:** a person; draft existing; page a clean repo-relative path;
// reason one line of at most maxSignReason characters; the git backend.
// **On no signature of the caller's:** NOT_ALLOWED. Nobody, publishers
// included, can withdraw another person's.
func (s *server) signWithdraw(ctx context.Context, body []byte) ([]byte, error) {
	id, _ := plugin.IdentityFromContext(ctx)
	if id.UserID == "" || id.Kind != "human" {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: only a person can withdraw a signature, and only their own")
	}
	var req struct {
		Draft  string `json:"draft"`
		Page   string `json:"page"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	if err := checkRelPath(req.Page); err != nil {
		return nil, err
	}
	reason, err := signText("reason", req.Reason, maxSignReason)
	if err != nil {
		return nil, err
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	defer s.signs.lock(draft, id.UserID)()

	d, err := s.loadSigns(ctx, draft)
	if err != nil {
		return nil, err
	}
	if d.unavailable {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "%v", errSignaturesUnavailable)
	}
	signed, withdrawn := d.ownSignatures(req.Page, id.UserID)
	if len(signed) == 0 && !withdrawn {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: you have no signature on %s in this draft", req.Page)
	}
	batch := newUUID()
	var rows []signRow
	for _, r := range signed {
		rows = append(rows, signRow{
			Kind: sign.KindWithdrawn, Repo: s.signs.repo, Draft: draft, RequestID: d.request.ID, PagePath: r.PagePath,
			UserID: id.UserID, Email: r.Email, Seq: d.nextSeq(r.PagePath, r.Email), Name: r.Name, Title: r.Title,
			Fingerprint: r.Fingerprint, PageVersion: r.PageVersion, DraftCommit: d.head, BatchID: batch,
			RefersTo: r.ID, Reason: reason,
		})
	}
	after, err := s.record(ctx, d, rows)
	if err != nil {
		return nil, err
	}
	if left, _ := after.ownSignatures(req.Page, id.UserID); len(left) > 0 {
		return nil, fmt.Errorf("wiki: your signature on %s changed while it was being withdrawn; look at the draft's signatures and try again", req.Page)
	}
	return json.Marshal(struct {
		Status  string `json:"status"`
		Draft   string `json:"draft"`
		Page    string `json:"page"`
		Already bool   `json:"already,omitempty"`
	}{"withdrawn", draft, req.Page, len(rows) == 0})
}

// ownSignatures are the signatures userID has on path that are not withdrawn,
// whether or not they still count: for each address, the latest row when it is
// a signature of theirs. withdrawn is true when a latest row is their
// withdrawal.
func (d *draftSigns) ownSignatures(path, userID string) (signed []signRow, withdrawn bool) {
	latest := map[string]signRow{}
	for _, r := range d.rows {
		if r.PagePath == path && (r.Kind == sign.KindSigned || r.Kind == sign.KindWithdrawn) && r.Seq > latest[r.Email].Seq {
			latest[r.Email] = r
		}
	}
	for _, r := range latest {
		switch {
		case r.UserID != userID:
		case r.Kind == sign.KindSigned:
			signed = append(signed, r)
		default:
			withdrawn = true
		}
	}
	slices.SortFunc(signed, func(a, b signRow) int { return strings.Compare(a.Email, b.Email) })
	return signed, withdrawn
}
