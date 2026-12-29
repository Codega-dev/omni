package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/review"
	"example.com/omni/plugin"
	"github.com/ricochet2200/glimmer/editors"
)

// A page's review: the comment threads on its text and its pending suggested
// edits, in glimmer's saved form (editors.Review).
//
// It is stored beside the page and never in it: one file a page on the draft's
// details branch, review/<page path>.json. So a comment or a suggestion never
// changes a page's version or what has to be signed, and never reaches trunk.
// Who may change what, and which times and authors the server decides, is
// internal/review; here that meets the draft's files.
//
// All details files of a draft share one version, the details branch's commit,
// so a comment on another page makes a write stale. Every write is therefore a
// loop: read, work the change out again on what is there now, write only if
// nothing moved in between.
//
// **invariant:** a review is written only as the outcome of review.Change.Apply
// on the review stored at the version the write is pinned to, or moved whole. A
// stored review that cannot be read is never written over.
// **invariant:** within this process, a draft's review writes and the last look
// and publish of the publish gate take turns (lockReview), so no suggestion is
// saved to a draft that is just being published and deleted.

const (
	// reviewDir holds the reviews of the draft's pages, and reviewGoneDir the
	// last review of each page the draft deleted. Nothing counts or shows the
	// second; it is what an undone deletion gets its comments back from, with
	// their authors, which a client's copy could not be trusted for.
	reviewDir     = "review/"
	reviewGoneDir = "review-deleted/"

	// maxReviewAttempts bounds the tries of one review write, and
	// reviewWaitMin and reviewWaitMax the pause between two: a random time up to
	// a limit that doubles from the first to the second.
	maxReviewAttempts = 10
	reviewWaitMin     = 10 * time.Millisecond
	reviewWaitMax     = 320 * time.Millisecond

	// reviewSaveTime bounds writing the reviews of a save whose pages are
	// committed. It does not use the caller's time: a client that has gone away
	// must not leave the pages without their reviews.
	reviewSaveTime = 15 * time.Second
)

// emptyReview is the review of a page that has none.
var emptyReview = json.RawMessage(`{"v":1,"comments":[],"suggestions":[],"removed":{}}`)

// reviewState is a page's review as the handlers answer it. Version is the blob
// id of the stored file, "" when there is none: it changes only when this page's
// review does.
type reviewState struct {
	Version string          `json:"version"`
	Review  json.RawMessage `json:"review"`
	// People are the display names of who wrote what is in Review, by user id, ""
	// for an account without a name. An id that is not there has no account. Left
	// out when Review names nobody, or when nobody could be looked up.
	People map[string]string `json:"people,omitempty"`
}

func stateOf(raw []byte) reviewState {
	if len(raw) == 0 {
		return reviewState{Review: emptyReview}
	}
	return reviewState{Version: backend.BlobVersion(raw), Review: raw}
}

// reviewLocks holds the turns of review writes.
type reviewLocks struct{ reviewMu [64]sync.Mutex }

// lockReview holds draft's turn for review writes until the returned func runs.
// The publish gate takes it while it holds its own lock, never the other way
// round.
func (l *reviewLocks) lockReview(draft string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(draft))
	m := &l.reviewMu[h.Sum32()%uint32(len(l.reviewMu))]
	m.Lock()
	return m.Unlock
}

// reviewFile is the details file of a page in dir (reviewDir or reviewGoneDir).
func reviewFile(dir, page string) string { return dir + page + ".json" }

// canReview reports whether a details file can be named after page. The git
// plugin takes a few page paths that it refuses as names of details files; such
// a page has no review, and asking for one would fail the whole read.
func canReview(page string) bool {
	return len(reviewFile(reviewGoneDir, page)) <= 1024 && utf8.ValidString(page) && !strings.ContainsFunc(page, unicode.IsControl) &&
		!slices.ContainsFunc(strings.Split(page, "/"), func(seg string) bool { return strings.EqualFold(seg, ".git") })
}

// reviewer is who a review write is by. It is used by one request.
type reviewer struct {
	id     string
	editor bool
	now    func() int64
	people accounts
	known  map[string]string // looked-up ids, to the user's or ""
}

// reviewer is ctx's caller.
//
// **On a caller with no user id:** NOT_ALLOWED: a comment must have an author.
func (s *server) reviewer(ctx context.Context, editor bool) (*reviewer, error) {
	id, _ := plugin.IdentityFromContext(ctx)
	if id.UserID == "" {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: sign in to comment or suggest")
	}
	now := s.now
	if now == nil {
		now = time.Now
	}
	return &reviewer{id: id.UserID, editor: editor, now: func() int64 { return now().Unix() }, people: s.signs.people, known: map[string]string{}}, nil
}

var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-([0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}$`)

// user answers the id of the user that id names, "" for none.
//
// **On error:** the lookup failed, so nothing is known.
func (w *reviewer) user(ctx context.Context, id string) (string, error) {
	if id == w.id {
		return id, nil
	}
	if w.people == nil || !uuidShape.MatchString(id) {
		return "", nil
	}
	if got, ok := w.known[id]; ok {
		return got, nil
	}
	a, err := w.people.Account(ctx, id)
	if err != nil && !errors.Is(err, errNoAccount) {
		return "", fmt.Errorf("wiki: look up who made a suggestion: %w", err)
	}
	w.known[id] = a.ID
	return a.ID, nil
}

// reviewChange is what one page of a request asks of its review.
type reviewChange struct {
	path string
	// sent is the review the client sent and base the one it had read; nil when
	// it did not send, or say.
	sent, base *editors.Review
	// from is the page this one was moved from: its review comes along.
	from string
	// deleted: the page is gone, and its review goes with it.
	deleted bool
	// left is the review found at path before the page was made, left behind by a
	// deletion whose details could not be written. It is not this page's.
	left *editors.Review
}

// readBase reads the review a client says it had read, nil for "".
func (s *server) readBase(ctx context.Context, page, version string) (*editors.Review, error) {
	if version == "" {
		return nil, nil
	}
	versions, err := s.versions()
	if err != nil {
		return nil, err
	}
	raw, err := versions.ReadVersion(ctx, version)
	if err != nil {
		return nil, fmt.Errorf("wiki: review of %s: read review_version %s: %w", page, version, err)
	}
	r, err := review.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("wiki: review of %s: review_version %s is not a review", page, version)
	}
	return &r, nil
}

// decodeReview reads the review of a request.
//
// **On a newer version:** UNSUPPORTED. **On one that is too big:** NOT_ALLOWED.
func decodeReview(page string, raw json.RawMessage) (*editors.Review, error) {
	if !canReview(page) {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "wiki: %q cannot have a review: its path is too long or has characters that are not allowed", page)
	}
	r, err := review.Decode(raw)
	if err != nil {
		return nil, reviewError(page, err)
	}
	return &r, nil
}

// reviewError gives an error of internal/review its code.
func reviewError(page string, err error) error {
	var refused *review.Refused
	switch {
	case errors.As(err, &refused):
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: review of %s refused: %v; nothing was saved", page, err)
	case errors.Is(err, review.ErrTooBig):
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: review of %s refused: %v", page, err)
	case errors.Is(err, review.ErrVersion):
		return plugin.Refusef(plugin.CodeUnsupported, "wiki: review of %s: %v", page, err)
	}
	return fmt.Errorf("wiki: review of %s: %w", page, err)
}

// reviewNames are the details files changes needs to see.
func reviewNames(changes []reviewChange) []string {
	names := []string{}
	for _, c := range changes {
		names = append(names, reviewFile(reviewDir, c.path))
		if !c.deleted {
			names = append(names, reviewFile(reviewGoneDir, c.path))
		}
		if c.from != "" && canReview(c.from) {
			names = append(names, reviewFile(reviewDir, c.from))
		}
	}
	return names
}

// planReviews works out what changes do to the reviews in st: the writes, none
// when there is nothing to change, and the state of each page that is not
// deleted.
//
// **On anything refused:** the coded error of reviewError.
func planReviews(ctx context.Context, st backend.MetaState, changes []reviewChange, who *reviewer) ([]backend.MetaOp, map[string]reviewState, error) {
	var ops []backend.MetaOp
	put := func(name string, raw []byte) {
		if !bytes.Equal(st.Files[name], raw) {
			ops = append(ops, backend.MetaOp{Op: backend.MetaPut, Name: name, Content: raw})
		}
	}
	remove := func(name string) {
		if _, ok := st.Files[name]; ok {
			ops = append(ops, backend.MetaOp{Op: backend.MetaDelete, Name: name})
		}
	}
	states := map[string]reviewState{}
	for _, c := range changes {
		live, gone := reviewFile(reviewDir, c.path), reviewFile(reviewGoneDir, c.path)
		raw := st.Files[live]
		if c.deleted {
			if len(raw) > 0 {
				put(gone, raw) // unread: a review that cannot be parsed goes too
			}
			remove(live)
			continue
		}
		var moved []byte
		if c.from != "" {
			moved = st.Files[reviewFile(reviewDir, c.from)]
			remove(reviewFile(reviewDir, c.from))
		}
		if len(raw) == 0 && c.sent == nil && len(moved) > 0 {
			put(live, moved) // unread, as above
			states[c.path] = stateOf(moved)
			continue
		}
		next, err := c.apply(ctx, raw, moved, st.Files[gone], who, put)
		if err != nil {
			return nil, nil, reviewError(c.path, err)
		}
		if next == nil {
			remove(live)
		} else {
			put(live, next)
		}
		states[c.path] = stateOf(next)
	}
	return ops, states, nil
}

// apply is c's page's review after c, nil for none. raw is what is stored,
// moved what comes from another page, and goneRaw what a deletion set aside; put
// writes a file.
func (c reviewChange) apply(ctx context.Context, raw, moved, goneRaw []byte, who *reviewer, put func(string, []byte)) ([]byte, error) {
	stored, err := review.Parse(raw)
	if err != nil {
		return nil, err
	}
	gone, err := review.Parse(goneRaw)
	if err != nil {
		log.Printf("wiki: the review set aside for %s cannot be read, so it is ignored: %v", c.path, err)
		gone = editors.Review{}
	}
	same := true // stored is what raw holds
	if c.left != nil {
		left := review.IDs(*c.left)
		stored = review.Without(stored, left)
		for id := range c.left.Removed {
			delete(stored.Removed, id)
		}
		gone, same = *c.left, false
		aside, err := review.Encode(gone)
		if err != nil {
			return nil, err
		}
		put(reviewFile(reviewGoneDir, c.path), aside)
	}
	if len(moved) > 0 {
		from, err := review.Parse(moved)
		if err != nil {
			return nil, err
		}
		stored, same = editors.MergeReview(stored, from), false
	}
	if c.sent != nil {
		next, changed, err := review.Change{
			Sent: *c.sent, Base: c.base, Caller: who.id, Editor: who.editor, Now: who.now(),
			User: func(id string) (string, error) { return who.user(ctx, id) },
		}.Apply(stored, gone)
		if err != nil {
			return nil, err
		}
		stored, same = next, same && !changed
	}
	if same {
		return raw, nil
	}
	if len(stored.Comments)+len(stored.Suggestions)+len(stored.Removed) == 0 {
		return nil, nil
	}
	return review.Encode(stored)
}

// writeReviews carries out changes as one details commit, starting over from
// what is stored whenever someone else wrote the draft's details in between.
//
// **Requires:** the caller holds lockReview(draft).
// **Ensures:** wrote is false when there was nothing to change, and then nothing
// was written.
// **On error:** a refusal (reviewError), an unknown draft, a git failure, or
// details that kept moving for maxReviewAttempts tries. Nothing was written,
// except that a write whose answer was lost may have landed; doing the same
// again is then harmless.
func (s *server) writeReviews(ctx context.Context, draft string, changes []reviewChange, who *reviewer) (states map[string]reviewState, wrote bool, err error) {
	names := reviewNames(changes)
	wait := reviewWaitMin
	for attempt := 1; ; attempt++ {
		st, err := s.readMeta(ctx, draft, names...)
		if err != nil {
			return nil, false, fmt.Errorf("wiki: reviews of draft %s: %w", draft, err)
		}
		ops, states, err := planReviews(ctx, st, changes, who)
		if err != nil || len(ops) == 0 {
			return states, false, err
		}
		base := st.Version
		res, err := s.writeMeta(ctx, draft, &base, ops)
		if err != nil {
			return nil, false, fmt.Errorf("wiki: reviews of draft %s: %w", draft, err)
		}
		if res.Status == backend.MetaWritten {
			return states, true, nil
		}
		if attempt == maxReviewAttempts {
			return nil, false, fmt.Errorf("wiki: reviews of draft %s: its details kept changing; try again", draft)
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(rand.N(wait)):
		}
		wait = min(2*wait, reviewWaitMax)
	}
}

// inDraft reports whether draft has a page at path.
//
// **On error:** an unknown draft or a git failure.
func (s *server) inDraft(ctx context.Context, draft, path string) (bool, error) {
	store, err := s.draftSource(draft)
	if err != nil {
		return false, err
	}
	if _, err := store.Read(ctx, path); err != nil {
		if absent(ctx, store, path) {
			return false, nil
		}
		return false, fmt.Errorf("wiki: read %s in draft %s: %w", path, draft, err)
	}
	return true, nil
}

// reviewArgs are the fields every review handler takes.
type reviewArgs struct {
	Draft string `json:"draft"`
	Path  string `json:"path"`
}

func (a *reviewArgs) check() (err error) {
	if a.Draft = strings.TrimSpace(a.Draft); a.Draft == "" {
		return errors.New("wiki: draft is required: the published pages have no reviews")
	}
	a.Path, err = resolvePagePath("", a.Path)
	return err
}

// reviewRead is wiki.review.read: a page's comments and pending suggestions.
//
// Request: { draft, path }. Answer: { version, review, people? }, with version ""
// and an empty review when the page has none; people is reviewState.People. A page the draft deleted answers what was
// left behind, if its review could not be removed with it.
//
// **On a page the draft does not have:** NOT_FOUND.
// **On a review of a newer version:** UNSUPPORTED.
// **On error:** a malformed request, no draft, an unknown draft, a git failure,
// or a stored review that cannot be read.
func (s *server) reviewRead(ctx context.Context, body []byte) ([]byte, error) {
	var req reviewArgs
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if err := req.check(); err != nil {
		return nil, err
	}
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	var raw []byte
	if name := reviewFile(reviewDir, req.Path); canReview(req.Path) {
		st, err := s.readMeta(ctx, req.Draft, name)
		if err != nil {
			return nil, fmt.Errorf("wiki: review of %s in draft %s: %w", req.Path, req.Draft, err)
		}
		raw = st.Files[name]
	}
	if len(raw) == 0 {
		if ok, err := s.inDraft(ctx, req.Draft, req.Path); err != nil {
			return nil, err
		} else if !ok {
			return nil, pageNotFound("wiki: page not found in draft %s: %s", req.Draft, req.Path)
		}
	}
	if _, err := review.Parse(raw); err != nil {
		return nil, reviewError(req.Path, err)
	}
	return json.Marshal(s.named(ctx, stateOf(raw)))
}

// reviewComment is wiki.review.comment: readers and editors comment on a page.
//
// Request: { draft, path, review, review_version? }. Answer: { version, review,
// people? }, the merged result. It is reviewWrite for someone who may not change
// suggestions, nor other people's comments: a request that does is refused, and
// suggestions sent back as they are stored, or as they were at review_version,
// are not a change.
func (s *server) reviewComment(ctx context.Context, body []byte) ([]byte, error) {
	return s.changeReview(ctx, body, false)
}

// reviewWrite is wiki.review.write: an editor changes a page's comments and
// suggestions.
//
// Request: { draft, path, review, review_version?, moved_from? }. Answer: {
// version, review, people? }, the merged result.
//
// review is merged into the stored one, so an item it leaves out is kept: the
// sender may not know it. What is gone is listed in its removed. review_version
// is the version the sender had read; with it, what they send back unchanged
// never undoes what somebody else changed meanwhile (review.Change.Base).
// moved_from finishes a page move whose save answered review_error: the review
// of that page, which the draft must no longer have, moves here first.
//
// The rules of who may change what are review.Change.Apply.
//
// **Requires:** a caller with a user id; path a page of the draft, or one that
// is gone and left its review behind.
// **On a change that is not allowed, or a review that is too big:** NOT_ALLOWED,
// naming every item; nothing is written.
// **On a page the draft does not have:** NOT_FOUND.
// **On a version above 1:** UNSUPPORTED.
// **On error:** a malformed request, an unknown draft, a git failure, or details
// that kept moving.
func (s *server) reviewWrite(ctx context.Context, body []byte) ([]byte, error) {
	return s.changeReview(ctx, body, true)
}

func (s *server) changeReview(ctx context.Context, body []byte, editor bool) ([]byte, error) {
	var req struct {
		reviewArgs
		Review        json.RawMessage `json:"review"`
		ReviewVersion string          `json:"review_version"`
		MovedFrom     string          `json:"moved_from"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if err := req.check(); err != nil {
		return nil, err
	}
	if !hasReview(req.Review) {
		return nil, errors.New("wiki: review is required")
	}
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	who, err := s.reviewer(ctx, editor)
	if err != nil {
		return nil, err
	}
	c := reviewChange{path: req.Path}
	if c.sent, err = decodeReview(c.path, req.Review); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.MovedFrom) != "" {
		if !editor {
			return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: only an editor may move a review")
		}
		if c.from, err = resolvePagePath("", req.MovedFrom); err != nil {
			return nil, err
		}
	}
	if c.base, err = s.readBase(ctx, c.path, strings.TrimSpace(req.ReviewVersion)); err != nil {
		return nil, err
	}
	unlock := sync.OnceFunc(s.lockReview(req.Draft))
	defer unlock()
	if err := s.checkReviewable(ctx, req.Draft, c, editor); err != nil {
		return nil, err
	}
	states, wrote, err := s.writeReviews(ctx, req.Draft, []reviewChange{c}, who)
	if err != nil {
		return nil, err
	}
	if wrote {
		s.announce(req.Draft, "", reviewPaths([]reviewChange{c}))
	}
	unlock()
	return json.Marshal(s.named(ctx, states[c.path]))
}

// checkReviewable refuses a write to a page the draft does not have. An editor
// may still write to the review such a page left behind, to settle it.
func (s *server) checkReviewable(ctx context.Context, draft string, c reviewChange, editor bool) error {
	if c.from != "" {
		if ok, err := s.inDraft(ctx, draft, c.from); err != nil {
			return err
		} else if ok {
			return plugin.Refusef(plugin.CodeNotAllowed, "wiki: %s was not moved: draft %s still has it", c.from, draft)
		}
	}
	ok, err := s.inDraft(ctx, draft, c.path)
	if err != nil || ok {
		return err
	}
	if editor {
		name := reviewFile(reviewDir, c.path)
		st, err := s.readMeta(ctx, draft, name)
		if err != nil {
			return fmt.Errorf("wiki: review of %s in draft %s: %w", c.path, draft, err)
		}
		if len(st.Files[name]) > 0 {
			return nil
		}
	}
	return pageNotFound("wiki: page not found in draft %s: %s", draft, c.path)
}

// hasReview reports whether a request holds a review.
func hasReview(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// reviewPaths are the pages whose reviews changes touch.
func reviewPaths(changes []reviewChange) []string {
	var out []string
	for _, c := range changes {
		out = append(out, c.path)
		if c.from != "" {
			out = append(out, c.from)
		}
	}
	return out
}

// --- saves -------------------------------------------------------------------

// savedReviews is the review half of one save (saveOnce): what it asks, checked
// before the pages are committed and written after.
type savedReviews struct {
	changes []reviewChange
	who     *reviewer
	// answer are the pages whose review the save's answer carries.
	answer []string
}

// planSaveReviews checks the review half of job against the draft as it is, and
// writes nothing. files are the draft's before the save, nil when not known.
//
// A save that sends no review and moves and deletes no page has none, except
// that a page made where an earlier page's review was left behind sets that
// aside.
//
// **On error:** whatever writing the reviews would refuse now, or details that
// cannot be read; for a save that asked nothing of a review neither stops it.
func (s *server) planSaveReviews(ctx context.Context, job saveJob, files map[string]string) (savedReviews, error) {
	var out savedReviews
	if _, err := s.draftFiles(); err != nil {
		for _, f := range job.files {
			if f.review != nil || f.movedFrom != "" {
				return out, err
			}
		}
		return out, nil
	}
	movedAway := map[string]bool{}
	var made []string
	asked := false
	for _, f := range job.files {
		_, had := files[f.path]
		created := files != nil && !had && canReview(f.path)
		if f.review == nil && (f.movedFrom == "" || isDataFile(f.path)) { // a data file has none to bring
			if created {
				made = append(made, f.path)
			}
			continue
		}
		asked = true
		c := reviewChange{path: f.path, sent: f.review, from: f.movedFrom}
		if !canReview(f.path) {
			if f.review == nil {
				continue // the page it comes from is deleted, and its review with it
			}
			return out, plugin.Refusef(plugin.CodeUnsupported, "wiki: %q cannot have a review", f.path)
		}
		var err error
		if c.base, err = s.readBase(ctx, f.path, f.reviewVersion); err != nil {
			return out, err
		}
		if created {
			made = append(made, f.path)
		}
		movedAway[f.movedFrom] = true
		out.changes, out.answer = append(out.changes, c), append(out.answer, f.path)
	}
	if asked {
		var err error
		if out.who, err = s.reviewer(ctx, true); err != nil {
			return out, err
		}
	}
	var st backend.MetaState // a draft not made yet has no details
	if job.draft != "" {
		for _, d := range job.deletes {
			if !movedAway[d.path] && canReview(d.path) {
				out.changes = append(out.changes, reviewChange{path: d.path, deleted: true})
			}
		}
		if len(made)+len(out.answer) > 0 {
			look := slices.Clone(out.changes)
			for _, p := range made {
				look = append(look, reviewChange{path: p})
			}
			var err error
			if st, err = s.readMeta(ctx, job.draft, reviewNames(look)...); err != nil {
				if asked {
					return out, fmt.Errorf("wiki: reviews of draft %s: %w", job.draft, err)
				}
				log.Printf("wiki: reviews of draft %s: %v", job.draft, err)
			}
		}
		if err := out.setAside(made, st); err != nil && asked {
			return out, err
		}
	}
	if !asked {
		return out, nil
	}
	_, _, err := planReviews(ctx, st, out.changes, out.who)
	return out, err
}

// setAside notes what st holds at the paths of pages that do not exist yet.
func (r *savedReviews) setAside(made []string, st backend.MetaState) error {
	for _, p := range made {
		raw := st.Files[reviewFile(reviewDir, p)]
		if len(raw) == 0 {
			continue
		}
		left, err := review.Parse(raw)
		if err != nil {
			return reviewError(p, err)
		}
		i := slices.IndexFunc(r.changes, func(c reviewChange) bool { return c.path == p })
		if i < 0 {
			r.changes = append(r.changes, reviewChange{path: p})
			i = len(r.changes) - 1
		}
		r.changes[i].left = &left
	}
	return nil
}

// saveReviews writes the review half of a save whose pages are committed to
// draft, and says in out how that went. It runs to the end even if the caller
// has gone away.
func (s *server) saveReviews(ctx context.Context, draft string, r savedReviews, out *saveOutcome) {
	if len(r.changes) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewSaveTime)
	defer cancel()
	unlock := sync.OnceFunc(s.lockReview(draft))
	defer unlock()
	states, _, err := s.writeReviews(ctx, draft, r.changes, r.who)
	unlock()
	if err != nil {
		log.Printf("wiki: draft %s is saved, but not its reviews: %v", draft, err)
		out.ReviewError = err.Error()
		return
	}
	for _, p := range r.answer {
		if out.Reviews == nil {
			out.Reviews = map[string]reviewState{}
		}
		out.Reviews[p] = states[p]
	}
	s.namePeople(ctx, out.Reviews)
}

// --- the drafts list and the publish gate ------------------------------------

// pendingPage is a page with suggestions nobody has settled.
type pendingPage struct {
	Path  string `json:"path"`
	Count int    `json:"count"`
	// Published is how many of Count a sync made of published text (draftSync).
	Published int `json:"published,omitempty"`
	// Unreadable: the page's stored review cannot be read, so it may have some.
	Unreadable bool `json:"unreadable,omitempty"`
}

// reviewTally is what a draft's reviews come to, at one version of its details.
type reviewTally struct {
	version string
	open    int
	pending []pendingPage // sorted by path
	pages   []reviewPage  // those with anything open, sorted by path
}

// reviewPage is what is open on one page of a draft, in wiki.draft.details.
type reviewPage struct {
	Path string `json:"path"`
	rowReview
}

// rowReview is a draft's reviews in wiki.drafts.list.
type rowReview struct {
	// CommentsOpen counts the threads that are open, Suggestions the pending
	// suggestions.
	CommentsOpen int `json:"comments_open"`
	Suggestions  int `json:"suggestions"`
	// Unreadable is how many pages' reviews cannot be read; they are in neither
	// count, and stop a publish.
	Unreadable int `json:"unreadable,omitempty"`
}

// tallyReviews reads every review of a draft, those of pages the draft no
// longer has or changes included.
func (s *server) tallyReviews(ctx context.Context, draft string) (reviewTally, error) {
	st, err := s.pickMeta(ctx, draft, backend.MetaPick{Prefix: reviewDir})
	if err != nil {
		return reviewTally{}, fmt.Errorf("wiki: reviews of draft %s: %w", draft, err)
	}
	out := reviewTally{version: st.Version}
	for name, raw := range st.Files {
		file, ok := strings.CutPrefix(name, reviewDir)
		if !ok {
			continue // more than was asked for
		}
		p := pendingPage{Path: strings.TrimSuffix(file, ".json")}
		page := reviewPage{Path: p.Path}
		r, err := review.Parse(raw)
		if err != nil {
			log.Printf("wiki: draft %s: the review of %s cannot be read: %v", draft, p.Path, err)
			p.Unreadable, page.Unreadable = true, 1
		}
		for _, t := range r.Comments {
			if t.Open {
				page.CommentsOpen++
			}
		}
		out.open += page.CommentsOpen
		for _, g := range r.Suggestions {
			if g.By == publishedBy {
				p.Published++
			}
		}
		if p.Count = len(r.Suggestions); p.Count > 0 || p.Unreadable {
			out.pending = append(out.pending, p)
		}
		if page.Suggestions = p.Count; page.rowReview != (rowReview{}) {
			out.pages = append(out.pages, page)
		}
	}
	slices.SortFunc(out.pages, func(a, b reviewPage) int { return strings.Compare(a.Path, b.Path) })
	slices.SortFunc(out.pending, func(a, b pendingPage) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// openOn is what is open on each page of a draft, as reviewOf last read it.
func (s *server) openOn(draft string) []reviewPage {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	return append([]reviewPage{}, s.reviews[draft].pages...)
}

// reviewOf is d's rowReview, read again only when the draft's details have
// changed; nil when it cannot be read.
func (s *server) reviewOf(ctx context.Context, d backend.DraftRow) *rowReview {
	if d.MetaVersion == "" {
		return &rowReview{}
	}
	s.checkMu.Lock()
	t, ok := s.reviews[d.ID]
	s.checkMu.Unlock()
	if !ok || t.version != d.MetaVersion {
		var err error
		if t, err = s.tallyReviews(ctx, d.ID); err != nil {
			log.Print(err)
			return nil
		}
		s.checkMu.Lock()
		if s.reviews == nil {
			s.reviews = map[string]reviewTally{}
		}
		s.reviews[d.ID] = t
		s.checkMu.Unlock()
	}
	out := &rowReview{CommentsOpen: t.open}
	for _, p := range t.pending {
		out.Suggestions += p.Count
		if p.Unreadable {
			out.Unreadable++
		}
	}
	return out
}

// suggestionsGate refuses to publish a draft with pending suggestions, which
// would be lost with the draft: nil when it has none.
func (s *server) suggestionsGate(ctx context.Context, draft string) (*publishOutcome, error) {
	t, err := s.tallyReviews(ctx, draft)
	if err != nil || len(t.pending) == 0 {
		return nil, err
	}
	out := &publishOutcome{Status: statusUnresolved, Draft: draft, Suggestions: t.pending}
	out.Message = describePending(t.pending)
	return out, nil
}

// whenSettled runs publish if the draft has no pending suggestions, and lets
// nobody save one, through this process, until it is done.
func (s *server) whenSettled(ctx context.Context, draft string, publish func() (*publishOutcome, error)) (*publishOutcome, error) {
	defer s.lockReview(draft)()
	if out, err := s.suggestionsGate(ctx, draft); out != nil || err != nil {
		return out, err
	}
	return publish()
}

// describePending is the text of an unresolved refusal.
func describePending(pages []pendingPage) string {
	total, unread := 0, 0
	var parts []string
	for i, p := range pages {
		total += p.Count
		if p.Unreadable {
			unread++
		}
		switch {
		case i == maxNamedErrors:
			parts = append(parts, fmt.Sprintf("and %d more pages", len(pages)-maxNamedErrors))
		case i > maxNamedErrors:
		case p.Unreadable:
			parts = append(parts, p.Path+" (its review can't be read)")
		default:
			parts = append(parts, fmt.Sprintf("%s (%d)", p.Path, p.Count))
		}
	}
	noun := "suggestions are"
	if total == 1 {
		noun = "suggestion is"
	}
	msg := fmt.Sprintf("%d %s still pending", total, noun)
	if total == 0 {
		msg = fmt.Sprintf("the reviews of %d pages can't be read, so they may hold pending suggestions", unread)
	}
	return msg + ": " + strings.Join(parts, ", ")
}
