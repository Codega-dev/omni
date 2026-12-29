package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/review"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// Mail about drafts: a draft was given to somebody, somebody commented on it,
// a save left it waiting for a signature it did not wait for, and a draft that
// was to go out at a set time did. The mail that asks for signatures, and its
// text, are sign_request.go's.
//
// Who is mailed is worked out anew for every event, from the draft and the
// event alone: there are no watchers and nothing to subscribe to. Text that a
// user writes (a comment, a page's owner) names accounts, never addresses to
// send to: only a person with an account here, who may use the wiki, is
// mailed, at that account's address. The caller is never mailed about what
// they did themselves.
//
// Mail follows the request it is about and never fails it: it is sent after the
// answer, and what cannot be sent is logged. Nothing is queued, so a mail that
// fails, or one in flight when the plugin stops, is lost.

const (
	// noticeTime bounds everything one event sends.
	noticeTime = 60 * time.Second
	// maxNoticed is how many people one event mails.
	maxNoticed = 50
	// noticePreview is how many characters of a comment its mail quotes.
	noticePreview = 500

	// The handlers that say who may be mailed: whoever may save drafts hears
	// about them, and whoever may read pages hears that one was published.
	mayEditHandler = "wiki.save"
	mayReadHandler = "wiki.page"
)

// notices is how the server mails about drafts. The zero value sends nothing.
type notices struct {
	on bool
	// name is what the mail calls the wiki, "" for "wiki"; appURL the web
	// address of the wiki, "" when the mail can hold no link.
	name, appURL string
	// sending counts the mails still on their way.
	sending sync.WaitGroup
}

// configure takes the settings of cfg.
func (n *notices) configure(cfg Config) {
	n.on, n.name, n.appURL = cfg.Notify, cmp.Or(cfg.MailName, cfg.Title), strings.TrimRight(cfg.AppURL, "/")
	if n.appURL != "" && cfg.Name != "" { // a further repository's pages are under its name
		n.appURL += "/" + cfg.Name
	}
}

func (n *notices) wikiName() string {
	if n.name == "" {
		return "wiki"
	}
	return n.name
}

// draftLink is the address of the list of drafts with draft opened, "" without
// an application address. It is the form garnish's wiki page reads.
func (n *notices) draftLink(draft string) string {
	if n.appURL == "" {
		return ""
	}
	return n.appURL + "/?view=drafts&draft=" + url.QueryEscape(draft)
}

// linkLine is a paragraph holding the address of draft, "" without one.
func (n *notices) linkLine(draft string) string {
	if link := n.draftLink(draft); link != "" {
		return "\n" + link + "\n"
	}
	return ""
}

// message is a mail's subject and text: said, then the link under lead, then
// the wiki's name.
func (n *notices) message(subject, said, lead, link string) (string, string) {
	text := said + "\n"
	if link != "" {
		text += "\n" + lead + "\n" + link + "\n"
	}
	return oneLine("[" + n.wikiName() + "] " + subject), text + "\n— " + n.wikiName() + "\n"
}

// oneLine is s without line breaks and other control characters, which in a
// mail's subject would end the header.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// withNotices is handlers with the ones that call for mail sending it.
func (s *server) withNotices(handlers []namedHandler) []namedHandler {
	for i, h := range handlers {
		switch h.name {
		case "wiki.draft.assign":
			handlers[i].fn = s.noticingAssign(h.fn)
		case "wiki.draft.comment":
			handlers[i].fn = s.noticingComment(h.fn)
		case "wiki.review.comment", "wiki.review.write":
			handlers[i].fn = s.noticingThreads(h.fn)
		case "wiki.save", "wiki.save_many":
			handlers[i].fn = s.noticingSave(s.noticingThreads(h.fn))
		}
	}
	return handlers
}

// noticing reports whether this server mails about drafts.
func (s *server) noticing() bool {
	return s.notices.on && s.signs.mail != nil && s.signs.people != nil && s.graph != nil
}

// later runs send after the request, with the plugin's own key.
func (s *server) later(ctx context.Context, send func(context.Context)) {
	ctx = plugin.AsSelf(context.WithoutCancel(ctx))
	s.notices.sending.Add(1)
	go func() {
		defer s.notices.sending.Done()
		ctx, cancel := context.WithTimeout(ctx, noticeTime)
		defer cancel()
		send(ctx)
	}()
}

// noticingAssign mails whom assign gives a draft to, unless they had it already
// or gave it to themselves.
func (s *server) noticingAssign(assign plugin.HandleFunc) plugin.HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var req struct {
			Draft    string `json:"draft"`
			Assignee string `json:"assignee"`
		}
		_ = json.Unmarshal(body, &req) // assign refuses what cannot be read
		draft, to := strings.TrimSpace(req.Draft), strings.TrimSpace(req.Assignee)
		if !s.noticing() || draft == "" || to == "" {
			return assign(ctx, body)
		}
		before, known := s.draftDetailsOf(ctx, draft)
		out, err := assign(ctx, body)
		if err != nil || !known || strings.EqualFold(before.Assignee, to) {
			return out, err
		}
		caller, _ := plugin.IdentityFromContext(ctx)
		s.later(ctx, func(ctx context.Context) {
			found := s.accountsFor(ctx, to)
			people := s.reachable(ctx, found, mayEditHandler, caller)
			name := draftTitle(draft, before)
			subject, text := s.notices.message(fmt.Sprintf("Draft %q was assigned to you", name),
				fmt.Sprintf("%s assigned draft %q to you.", s.callerName(ctx, caller), name),
				"Open it here:", s.notices.draftLink(draft))
			s.mailEach(ctx, draft, people, subject, text)
		})
		return out, nil
	}
}

// noticingComment mails about a comment on a draft.
func (s *server) noticingComment(comment plugin.HandleFunc) plugin.HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		out, err := comment(ctx, body)
		if err != nil || !s.noticing() {
			return out, err
		}
		var req struct {
			Draft   string `json:"draft"`
			Comment string `json:"comment"`
		}
		if json.Unmarshal(body, &req) == nil {
			s.noticeComments(ctx, strings.TrimSpace(req.Draft), []string{req.Comment})
		}
		return out, nil
	}
}

// noticingThreads mails about the comment threads a write of page reviews
// starts. A reply starts none: the thread's people are talking already.
func (s *server) noticingThreads(write plugin.HandleFunc) plugin.HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		draft, pages := reviewedPages(body)
		caller, _ := plugin.IdentityFromContext(ctx)
		if !s.noticing() || len(pages) == 0 || caller.UserID == "" {
			return write(ctx, body)
		}
		before := map[string]bool{}
		known := true
		if draft != "" {
			_, known = s.threads(ctx, draft, pages, before)
		}
		out, err := write(ctx, body)
		if err != nil || !known {
			return out, err
		}
		if draft == "" { // the save made the draft
			var res struct {
				Draft string `json:"draft"`
			}
			if json.Unmarshal(out, &res) != nil || res.Draft == "" {
				return out, nil
			}
			draft = res.Draft
		}
		after, _ := s.threads(ctx, draft, pages, nil)
		var started []string
		for _, t := range after {
			if !before[t.id] && t.author == caller.UserID {
				started = append(started, t.text)
			}
		}
		if len(started) > 0 {
			s.noticeComments(ctx, draft, started)
		}
		return out, nil
	}
}

// reviewedPages are the draft a request writes to and the pages whose review it
// writes, with the ones those reviews move from.
func reviewedPages(body []byte) (draft string, pages []string) {
	type page struct {
		Path      string          `json:"path"`
		Review    json.RawMessage `json:"review"`
		MovedFrom string          `json:"moved_from"`
	}
	var req struct {
		page
		Draft string `json:"draft"`
		Files []page `json:"files"`
	}
	if json.Unmarshal(body, &req) != nil {
		return "", nil
	}
	for _, p := range append(req.Files, req.page) {
		if !hasReview(p.Review) {
			continue
		}
		for _, name := range []string{p.Path, p.MovedFrom} {
			if name == "" {
				continue
			}
			if clean, err := resolvePagePath("", name); err == nil && canReview(clean) {
				pages = append(pages, clean)
			}
		}
	}
	return strings.TrimSpace(req.Draft), pages
}

type startedThread struct{ id, author, text string }

// threads are the comment threads on pages of draft, adding their ids to ids
// when it is not nil. ok is false when the draft's reviews cannot be read, so
// that nothing is known.
func (s *server) threads(ctx context.Context, draft string, pages []string, ids map[string]bool) (out []startedThread, ok bool) {
	names := make([]string, len(pages))
	for i, p := range pages {
		names[i] = reviewFile(reviewDir, p)
	}
	st, err := s.readMeta(ctx, draft, names...)
	if err != nil {
		log.Printf("wiki: comments of draft %s: %v", draft, err)
		return nil, false
	}
	for _, name := range names {
		r, err := review.Parse(st.Files[name])
		if err != nil {
			continue
		}
		for _, t := range r.Comments {
			out = append(out, startedThread{t.ID, t.Author, t.Text})
			if ids != nil {
				ids[t.ID] = true
			}
		}
	}
	return out, true
}

// noticeComments mails about comments the caller made on draft: the owners of
// the pages it changes, whoever made it and whoever a comment mentions.
func (s *server) noticeComments(ctx context.Context, draft string, comments []string) {
	if draft == "" || len(comments) == 0 {
		return
	}
	caller, _ := plugin.IdentityFromContext(ctx)
	s.later(ctx, func(ctx context.Context) {
		details, ok := s.draftDetailsOf(ctx, draft)
		if !ok {
			return
		}
		found := s.accountsFor(ctx, details.Creator)
		found = append(found, s.pageOwners(ctx, draft)...)
		for _, c := range comments {
			found = append(found, s.mentioned(ctx, c)...)
		}
		people := s.reachable(ctx, found, mayEditHandler, caller)
		if len(people) == 0 {
			return
		}
		name, who := draftTitle(draft, details), s.callerName(ctx, caller)
		quoted := make([]string, len(comments))
		for i, c := range comments {
			quoted[i] = preview(c)
		}
		subject, text := s.notices.message(fmt.Sprintf("New comment on draft %q from %s", name, who),
			fmt.Sprintf("%s commented on draft %q:\n\n%s", who, name, strings.Join(quoted, "\n\n")),
			"Open it here:", s.notices.draftLink(draft))
		s.mailEach(ctx, draft, people, subject, text)
	})
}

// noticingSave mails the signers a save newly waits for, on a draft signatures
// were asked for: people whose signature the edit made stale, and people a page
// newly names. Saving again without a new gap mails nobody.
func (s *server) noticingSave(save plugin.HandleFunc) plugin.HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		out, err := save(ctx, body)
		if err != nil || !s.noticing() || s.signs.store == nil {
			return out, err
		}
		var req, res struct {
			Draft string `json:"draft"`
		}
		_, _ = json.Unmarshal(body, &req), json.Unmarshal(out, &res)
		draft := strings.TrimSpace(req.Draft)
		if draft == "" {
			draft = res.Draft
		}
		if draft == "" {
			return out, nil
		}
		caller, _ := plugin.IdentityFromContext(ctx)
		s.later(ctx, func(ctx context.Context) { s.noticeNewlyMissing(ctx, draft, sign.NormaliseEmail(caller.Email)) })
		return out, nil
	}
}

// noticeNewlyMissing mails, with the mail that asks for a signature, those the
// draft waits for who were never mailed, or who have signed since they were.
// editor, who just saved, is left out.
func (s *server) noticeNewlyMissing(ctx context.Context, draft, editor string) {
	st, err := s.readMeta(ctx, draft, signRequestFile)
	var asked signRequest
	if err == nil {
		asked, err = parseSignRequest(st)
	}
	if err == nil && !asked.open() {
		return
	}
	var d *draftSigns
	if err == nil {
		d, err = s.loadSigns(ctx, draft)
	}
	if err != nil {
		log.Printf("wiki: who now has to sign draft %s: %v", draft, err)
		return
	}
	waits := d.missing()
	for _, g := range d.groups() {
		waits = append(waits, g.Any...)
	}
	slices.Sort(waits)
	signedSince := func(who, stamp string) bool {
		last, err := time.Parse(time.RFC3339Nano, stamp)
		return err != nil || slices.ContainsFunc(d.rows, func(r signRow) bool {
			return r.Kind == sign.KindSigned && r.Email == who && r.CreatedAt != nil && r.CreatedAt.After(last)
		})
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	var send []string
	// The times are claimed in the write itself, so two saves send one mail.
	r, err := s.updateSignRequest(ctx, draft, func(r *signRequest) bool {
		send = nil
		for _, e := range slices.Compact(waits) {
			if !r.open() || e == editor || !signedSince(e, r.Sent[e]) {
				continue
			}
			if r.Sent == nil {
				r.Sent = map[string]string{}
			}
			r.Sent[e] = stamp
			send = append(send, e)
		}
		return len(send) > 0
	})
	if err != nil {
		log.Printf("wiki: who now has to sign draft %s: %v", draft, err)
		return
	}
	s.releaseFailed(ctx, draft, stamp, s.emailSigners(ctx, d, send, r.By))
}

// publishNotice gathers who is to hear that draft was published at its set
// time, which has to happen while the draft is still there. Call sent once it
// is published. They are the people whose signature the draft needs and whoever
// made it. A publish somebody makes by hand mails nobody: they see it happen.
func (s *server) publishNotice(ctx context.Context, draft string) (sent func()) {
	if !s.noticing() {
		return func() {}
	}
	details, ok := s.draftDetailsOf(ctx, draft)
	if !ok {
		return func() {}
	}
	refs := []string{details.Creator}
	if d, err := s.loadSigns(ctx, draft); err != nil {
		log.Printf("wiki: who signs draft %s: %v", draft, err)
	} else {
		for _, p := range d.pages {
			refs = append(refs, p.Requirement.Signers...)
			refs = append(refs, p.Requirement.AnyOf...)
		}
	}
	name := draftTitle(draft, details)
	return func() {
		s.later(ctx, func(ctx context.Context) {
			var found []account
			for _, r := range refs {
				found = append(found, s.accountsFor(ctx, r)...)
			}
			// Nobody is left out as the caller: whoever scheduled it is not
			// there to see it go out.
			people := s.reachable(ctx, found, mayReadHandler, plugin.Identity{})
			link := ""
			if s.notices.appURL != "" {
				link = s.notices.appURL + "/"
			}
			subject, text := s.notices.message(fmt.Sprintf("Draft %q published", name),
				fmt.Sprintf("Draft %q was published on schedule.", name), "Read it here:", link)
			s.mailEach(ctx, draft, people, subject, text)
		})
	}
}

// draftDetailsOf is the draft's details. ok is false when they cannot be read.
func (s *server) draftDetailsOf(ctx context.Context, draft string) (backend.DraftDetails, bool) {
	var d backend.DraftDetails
	st, err := s.readMeta(ctx, draft, draftFile)
	if err == nil {
		if raw, has := st.Files[draftFile]; has {
			err = json.Unmarshal(raw, &d)
		}
	}
	if err != nil {
		log.Printf("wiki: details of draft %s: %v", draft, err)
		return d, false
	}
	return d, true
}

// draftTitle is what people call the draft.
func draftTitle(draft string, d backend.DraftDetails) string {
	if d.Name != "" {
		return d.Name
	}
	return draft
}

// pageOwners are the accounts the changed pages of draft name as their owner,
// by address or by name. A name two accounts have names neither.
func (s *server) pageOwners(ctx context.Context, draft string) []account {
	ch, err := s.changes(ctx, draft)
	if err != nil {
		log.Printf("wiki: owners of draft %s: %v", draft, err)
		return nil
	}
	store, err := s.draftSource(draft)
	if err != nil {
		log.Printf("wiki: owners of draft %s: %v", draft, err)
		return nil
	}
	var owners []string
	for _, f := range visibleChanges(ch) {
		if !strings.HasSuffix(strings.ToLower(f.Path), ".md") || f.Status == "D" {
			continue
		}
		raw, err := store.Read(ctx, f.Path)
		if err != nil {
			continue
		}
		meta, _, _ := frontmatter.Extract(raw) // unreadable front matter names nobody
		// Several owners are answered as one line.
		for _, o := range strings.Split(meta.Owner, ",") {
			if o = strings.TrimSpace(o); o != "" && !slices.Contains(owners, o) {
				owners = append(owners, o)
			}
		}
	}
	var out []account
	for _, o := range owners[:min(len(owners), maxNoticed)] {
		out = append(out, s.accountsFor(ctx, o)...)
	}
	return out
}

var (
	// mentionedUser is a person picked from a list, as omni writes mentions.
	mentionedUser = regexp.MustCompile(`\[(@[^\]\n]*)\]\(user:([0-9A-Fa-f-]{36})\)`)
	// mentionedAddress and mentionedName are mentions typed by hand.
	mentionedAddress = regexp.MustCompile(`@([A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,})`)
	mentionedName    = regexp.MustCompile(`(^|[^A-Za-z0-9._%+\-])@([A-Za-z0-9][A-Za-z0-9._\-]{1,63})`)
)

// mentioned are the accounts text mentions: picked from a list, by address, or
// by the part of an address before its "@".
func (s *server) mentioned(ctx context.Context, text string) []account {
	var out []account
	left := maxNoticed
	take := func(found []account) {
		if left > 0 {
			out = append(out, found...)
			left--
		}
	}
	for _, m := range mentionedUser.FindAllStringSubmatch(text, -1) {
		take(s.accountByID(ctx, m[2]))
	}
	text = mentionedUser.ReplaceAllString(text, " ")
	for _, m := range mentionedAddress.FindAllStringSubmatch(text, -1) {
		take(s.accountsWhere(ctx, "email", likeText(m[1])))
	}
	text = mentionedAddress.ReplaceAllString(text, " ")
	for _, m := range mentionedName.FindAllStringSubmatch(text, -1) {
		// A full stop ends a sentence and is no part of a name.
		if name := strings.TrimRight(m[2], "._-"); name != "" {
			take(s.accountsWhere(ctx, "email", likeText(name)+"@%"))
		}
	}
	return out
}

// accountsFor are the accounts ref names: a user id, an address or a name. A
// name that two accounts have names neither.
func (s *server) accountsFor(ctx context.Context, ref string) []account {
	switch ref = strings.TrimSpace(ref); {
	case ref == "" || ref == "anonymous":
		return nil
	case uuidShape.MatchString(ref):
		return s.accountByID(ctx, ref)
	case strings.Contains(ref, "@"):
		return s.accountsWhere(ctx, "email", likeText(ref))
	}
	found := s.accountsWhere(ctx, "name", likeText(ref))
	if len(found) != 1 {
		return nil
	}
	return found
}

func (s *server) accountByID(ctx context.Context, id string) []account {
	a, err := s.signs.people.Account(ctx, id)
	if err != nil {
		if !errors.Is(err, errNoAccount) {
			log.Printf("wiki: look up %s to mail them: %v", id, err)
		}
		return nil
	}
	return []account{a}
}

// likeText is s as a LIKE pattern that matches only s.
func likeText(s string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(s)
}

const (
	noticeByEmail = `query($like: String!) { users(filter: {disabled: {_eq: false}, kind: {_eq: human}, email: {_ilike: $like}}, limit: 10) { id email name } }`
	noticeByName  = `query($like: String!) { users(filter: {disabled: {_eq: false}, kind: {_eq: human}, name: {_ilike: $like}}, limit: 10) { id email name } }`
)

// accountsWhere are the active people whose field, "email" or "name", is like
// pattern, whatever its case.
func (s *server) accountsWhere(ctx context.Context, field, pattern string) []account {
	query := noticeByEmail
	if field == "name" {
		query = noticeByName
	}
	raw, err := s.graph.Execute(ctx, query, map[string]any{"like": pattern})
	var out struct {
		Users []struct {
			ID    string  `json:"id"`
			Email string  `json:"email"`
			Name  *string `json:"name"`
		} `json:"users"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		log.Printf("wiki: look up people to mail: %v", err)
		return nil
	}
	found := make([]account, len(out.Users))
	for i, u := range out.Users {
		found[i] = account{ID: u.ID, Email: u.Email}
		if u.Name != nil {
			found[i].Name = *u.Name
		}
	}
	return found
}

// reachable are those of found who have an address, are not the caller and may
// use handler, each once, in order of address.
func (s *server) reachable(ctx context.Context, found []account, handler string, caller plugin.Identity) []account {
	seen := map[string]bool{strings.ToLower(caller.Email): true}
	var out []account
	for _, a := range found {
		key := strings.ToLower(strings.TrimSpace(a.Email))
		if key == "" || seen[key] || (caller.UserID != "" && a.ID == caller.UserID) || len(out) == maxNoticed {
			continue
		}
		seen[key] = true
		if s.mayUse(ctx, a.ID, handler) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b account) int { return strings.Compare(strings.ToLower(a.Email), strings.ToLower(b.Email)) })
	return out
}

// noticeMayQuery asks omni whether a user may invoke a handler of this plugin;
// only the plugin that serves a handler may ask that about somebody else.
const noticeMayQuery = `query($resource: String!, $user: ID!) { may: canPerform(resource: $resource, action: "invoke", user: $user) }`

// noticeMayInGroupQuery is noticeMayQuery for a repository that belongs to a group,
// whose people alone hear of its drafts.
const noticeMayInGroupQuery = `query($resource: String!, $user: ID!, $group: ID!) { may: canPerform(resource: $resource, action: "invoke", user: $user, groupId: $group) }`

// mayUse reports whether the user may invoke handler in this repository. When that
// cannot be asked, they are taken not to.
func (s *server) mayUse(ctx context.Context, userID, handler string) bool {
	doc, vars := noticeMayQuery, map[string]any{"resource": "handler:" + handler, "user": userID}
	if s.group != "" {
		doc, vars["group"] = noticeMayInGroupQuery, s.group
	}
	raw, err := s.graph.Execute(ctx, doc, vars)
	var out struct {
		May *bool `json:"may"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil || out.May == nil {
		log.Printf("wiki: whether %s may be mailed about drafts is unknown, so they are not: %v", userID, err)
		return false
	}
	return *out.May
}

// callerName is what the mail calls the caller: their account's name, else
// their address.
func (s *server) callerName(ctx context.Context, caller plugin.Identity) string {
	if caller.UserID != "" {
		for _, a := range s.accountByID(ctx, caller.UserID) {
			if name := a.printedName(); name != "" {
				return oneLine(name)
			}
		}
	}
	if caller.Email != "" {
		return caller.Email
	}
	return "Someone"
}

// preview is a comment as a mail quotes it: mentions as names, cut short.
func preview(comment string) string {
	text := strings.TrimSpace(mentionedUser.ReplaceAllString(comment, "$1"))
	if r := []rune(text); len(r) > noticePreview {
		return string(r[:noticePreview]) + "…"
	}
	return text
}

// mailEach sends one mail to each of people, so that none learns the others.
func (s *server) mailEach(ctx context.Context, draft string, people []account, subject, text string) {
	for _, p := range people {
		if err := s.signs.mail.Send(ctx, p.Email, subject, text); err != nil {
			log.Printf("wiki: email %s about draft %s: %v", p.Email, draft, err)
		}
	}
}
