package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// Asking for signatures. Saving a draft asks nobody for anything; an editor
// asks when it is ready, which opens the draft for signing and emails the
// people it waits for. The request lives in the draft's details, so it makes no
// commit on the draft and cannot change a fingerprint.

const (
	// signResendAfter is how long a signer is left alone after an email, however
	// often signatures are asked for, taken back and asked for again.
	signResendAfter = 10 * time.Minute
	// signMailTime bounds sending all the emails of one request, inside the 30
	// seconds a handler has.
	signMailTime = 20 * time.Second
	// signMailsAtOnce is how many emails are sent at a time.
	signMailsAtOnce = 8
)

// The statuses of a signEmail.
const (
	emailSent   = "sent"
	emailFailed = "failed"
	// emailRecent: the person was emailed less than signResendAfter ago.
	emailRecent = "recent"
)

// signEmail is what happened to one signer's email.
type signEmail struct {
	Email  string `json:"email"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// signaturesRequest is wiki.signatures.request: open a draft for signing and
// email the people it waits for.
//
// Request: { draft }. Answer: { draft, requested: true, requested_by,
// requested_at, missing, any_of?: [{path, any_of}], emails: [{email, status:
// sent | failed | recent, error?}] }. missing is everybody who has still to
// sign. any_of are the pages that also wait for one signature from a group, the
// published page's signers; the whole group is emailed, and told that one of
// them is enough. emails leaves out the caller, who knows.
//
// The request is stored in the draft's details first, with compare-and-swap,
// so an email that fails never loses it: the answer says who was not reached,
// and asking again tries them at once. Asking again keeps who asked first and
// emails only people who have still to sign and were last emailed more than
// signResendAfter ago (recent otherwise). The time is claimed in the same
// write that records the request, so two people asking at once send one email
// each.
//
// **Requires:** draft non-blank and existing; a signed-in caller; the git
// backend.
// **On a draft with new errors, no page that needs a signature, a page whose
// signers cannot be read or that cannot be signed, or no WikiSignatures
// table:** NOT_ALLOWED with the reason; nothing is stored and nobody is
// emailed.
// **On error:** a git failure, or details that kept moving for maxMetaAttempts
// tries; nobody is emailed.
func (s *server) signaturesRequest(ctx context.Context, body []byte) ([]byte, error) {
	draft, by, err := s.requestArgs(ctx, body)
	if err != nil {
		return nil, err
	}
	d, err := s.checkRequestable(ctx, draft)
	if err != nil {
		return nil, err
	}
	caller, _ := plugin.IdentityFromContext(ctx)
	missing, groups := d.missing(), d.groups()
	ask := slices.Clone(missing)
	for _, g := range groups {
		ask = append(ask, g.Any...)
	}
	slices.Sort(ask)
	ask = slices.Compact(ask)
	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339Nano)
	var emails []signEmail
	var send []string
	req, err := s.updateSignRequest(ctx, draft, func(r *signRequest) bool {
		emails, send = nil, nil
		changed := !r.open()
		if changed {
			r.Status, r.By, r.At = signRequested, by, now.Format(time.RFC3339)
		}
		for _, e := range ask {
			if e == sign.NormaliseEmail(caller.Email) {
				continue
			}
			if last, err := time.Parse(time.RFC3339Nano, r.Sent[e]); err == nil && now.Sub(last) < signResendAfter {
				emails = append(emails, signEmail{Email: e, Status: emailRecent})
				continue
			}
			if r.Sent == nil {
				r.Sent = map[string]string{}
			}
			r.Sent[e], changed = stamp, true
			send = append(send, e)
		}
		return changed
	})
	if err != nil {
		return nil, fmt.Errorf("wiki: ask for signatures on draft %s: %w", draft, err)
	}
	sent := s.emailSigners(ctx, d, send, by)
	s.releaseFailed(ctx, draft, stamp, sent)
	emails = append(emails, sent...)
	slices.SortFunc(emails, func(a, b signEmail) int { return strings.Compare(a.Email, b.Email) })
	return json.Marshal(struct {
		Draft       string      `json:"draft"`
		Requested   bool        `json:"requested"`
		RequestedBy string      `json:"requested_by"`
		RequestedAt string      `json:"requested_at"`
		Missing     []string    `json:"missing"`
		AnyOf       []signGroup `json:"any_of,omitempty"`
		Emails      []signEmail `json:"emails"`
	}{draft, true, req.By, req.At, append([]string{}, missing...), groups, append([]signEmail{}, emails...)})
}

// signaturesUnrequest is wiki.signatures.unrequest: nobody can sign the draft
// until signatures are asked for again.
//
// Request: { draft }. Answer: { draft, requested: false }. Signatures already
// given stay: they are tied to what was signed and remain true of it. Nobody
// is emailed. It is allowed whatever state the draft is in, and on a draft that
// is not open changes nothing.
//
// **Requires:** draft non-blank and existing; a signed-in caller; the git
// backend.
func (s *server) signaturesUnrequest(ctx context.Context, body []byte) ([]byte, error) {
	draft, by, err := s.requestArgs(ctx, body)
	if err != nil {
		return nil, err
	}
	_, err = s.updateSignRequest(ctx, draft, func(r *signRequest) bool {
		if !r.open() {
			return false
		}
		r.Status, r.By, r.At = signUnrequested, by, time.Now().UTC().Format(time.RFC3339)
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("wiki: take back the request for signatures on draft %s: %w", draft, err)
	}
	return json.Marshal(struct {
		Draft     string `json:"draft"`
		Requested bool   `json:"requested"`
	}{draft, false})
}

// requestArgs reads a { draft } request and who is making it: their email,
// else their user id.
func (s *server) requestArgs(ctx context.Context, body []byte) (draft, by string, err error) {
	if draft, err = draftArg(body); err != nil {
		return "", "", err
	}
	id, _ := plugin.IdentityFromContext(ctx)
	if by = sign.NormaliseEmail(id.Email); by == "" {
		by = id.UserID
	}
	if by == "" {
		return "", "", plugin.Refusef(plugin.CodeNotAllowed, "wiki: sign in to ask for signatures")
	}
	if err := s.needDrafts(); err != nil {
		return "", "", err
	}
	return draft, by, nil
}

// checkRequestable reads a draft's signatures and refuses when asking for them
// would waste people's time: a fix to the draft clears every signature, so it
// must be ready first.
//
// **Ensures:** the errors were counted at the commit the signatures were read
// at.
func (s *server) checkRequestable(ctx context.Context, draft string) (*draftSigns, error) {
	chk, err := s.checkDraft(ctx, draft, nil, nil)
	if err != nil {
		return nil, err
	}
	d, err := s.signsAt(ctx, chk.trees)
	if err != nil {
		return nil, err
	}
	if d.unavailable {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "%v", errSignaturesUnavailable)
	}
	refuse := func(format string, args ...any) error {
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: ask for signatures on %s refused: "+format, append([]any{draft}, args...)...)
	}
	if chk.result.Counts.NewErrors > 0 {
		return nil, refuse("%s; fix them first", describeNewErrors(newErrors(chk.result)))
	}
	needed := false
	for i := range d.pages {
		p := &d.pages[i]
		switch {
		case p.Requirement.Status == sign.Unknown:
			return nil, refuse("who must sign %s can't be read: %s", p.Path, p.Requirement.Why)
		case p.Requirement.Status == sign.Required && p.Problem != "":
			return nil, refuse("%s can't be signed: %s", p.Path, p.Problem)
		case p.Requirement.Status == sign.Required:
			needed = true
		}
	}
	if !needed {
		return nil, refuse("no page in it needs a signature")
	}
	return d, nil
}

// updateSignRequest changes a draft's request with compare-and-swap on its
// details: change is given the request as stored, and runs again from a new
// read when someone else wrote the details in between. It reports whether it
// changed anything; when not, nothing is written.
//
// **Ensures:** a stored request always has an ID, made once and then kept.
// Every other file of the details is untouched.
// **On error:** an unknown draft, details that cannot be read, a git failure,
// or details that kept moving for maxMetaAttempts tries.
func (s *server) updateSignRequest(ctx context.Context, draft string, change func(*signRequest) bool) (signRequest, error) {
	for range maxMetaAttempts {
		st, err := s.readMeta(ctx, draft, signRequestFile)
		if err != nil {
			return signRequest{}, err
		}
		r, err := parseSignRequest(st)
		if err != nil {
			return signRequest{}, err
		}
		if !change(&r) {
			return r, nil
		}
		r.Schema = 1
		if r.ID == "" {
			r.ID = newUUID()
		}
		raw, err := json.Marshal(r)
		if err != nil {
			return signRequest{}, err
		}
		base := st.Version
		res, err := s.writeMeta(ctx, draft, &base, []backend.MetaOp{{Op: backend.MetaPut, Name: signRequestFile, Content: raw}})
		if err != nil {
			return signRequest{}, err
		}
		if res.Status == backend.MetaWritten {
			return r, nil
		}
	}
	return signRequest{}, errors.New("its details kept changing; try again")
}

// emailSigners emails each person in to about the pages they have to sign, a
// few at a time, and says what happened to each, in the same order.
func (s *server) emailSigners(ctx context.Context, d *draftSigns, to []string, by string) []signEmail {
	out := make([]signEmail, len(to))
	if len(to) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, signMailTime)
	defer cancel()
	name := d.draft
	if det, err := s.detailsOf(ctx, d.draft); err == nil && strings.TrimSpace(det.Name) != "" {
		name = strings.Join(strings.Fields(det.Name), " ")
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, signMailsAtOnce)
	for i, addr := range to {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			out[i] = signEmail{Email: addr, Status: emailSent}
			subject, text := signMail(d, addr, name, by)
			text += s.notices.linkLine(d.draft)
			err := errors.New("email is not set up")
			if s.signs.mail != nil {
				err = s.signs.mail.Send(ctx, addr, subject, text)
			}
			if err != nil {
				log.Printf("wiki: email %s about signing draft %s: %v", addr, d.draft, err)
				out[i].Status, out[i].Error = emailFailed, err.Error()
			}
		}()
	}
	wg.Wait()
	return out
}

// signMail is the email one signer gets. Pages that need this very person come
// first, then those that need one of several people, with what the draft does to
// the page and who the others are.
func signMail(d *draftSigns, addr, name, by string) (subject, text string) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s asks you to sign the draft %q in the wiki.\n", by, name)
	var own, group []string
	for i := range d.pages {
		p := &d.pages[i]
		if slices.Contains(p.State.Missing, addr) {
			own = append(own, "- "+p.Path+"\n")
		}
		if slices.Contains(p.State.MissingAnyOf, addr) {
			group = append(group, fmt.Sprintf("- %s: the draft %s. Any one of: %s\n", p.Path, p.groupWhy(), strings.Join(p.State.MissingAnyOf, ", ")))
		}
	}
	if len(own) > 0 {
		b.WriteString("\nPages that need your signature:\n" + strings.Join(own, ""))
	}
	if len(group) > 0 {
		b.WriteString("\nPages you are a signer of, where one signature from the current signers is enough:\n" + strings.Join(group, ""))
	}
	b.WriteString("\nOpen the draft in the wiki, read the pages and sign them there. " +
		"You will be asked to sign in again when you sign.\n")
	return "Your signature is needed: " + name, b.String()
}

// groupWhy is what a draft does to p that one of its published signers has to
// approve.
func (p *signPage) groupWhy() string {
	switch {
	case p.Change == changedDeleted:
		return "deletes or moves the page"
	case len(p.Requirement.Signers) > 0:
		return "replaces all of its signers"
	}
	return "removes all of its signers"
}

// releaseFailed forgets the claimed time of every email that failed, so asking
// again tries those people at once. It is best effort: when it fails they wait
// out signResendAfter.
func (s *server) releaseFailed(ctx context.Context, draft, stamp string, sent []signEmail) {
	failed := slices.DeleteFunc(slices.Clone(sent), func(e signEmail) bool { return e.Status != emailFailed })
	if len(failed) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := s.updateSignRequest(ctx, draft, func(r *signRequest) bool {
		changed := false
		for _, e := range failed {
			if r.Sent[e.Email] == stamp {
				delete(r.Sent, e.Email)
				changed = true
			}
		}
		return changed
	})
	if err != nil {
		log.Printf("wiki: draft %s: forget the emails that failed: %v", draft, err)
	}
}
