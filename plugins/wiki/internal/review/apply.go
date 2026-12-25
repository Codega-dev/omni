package review

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ricochet2200/glimmer/editors"
)

// Change is one person's request to change a page's review.
type Change struct {
	// Sent is the state they sent, as Decode answered it.
	Sent editors.Review
	// Base is the state they last read, nil when they did not say. With it, a
	// value they sent back as they read it is not a change, even if someone else
	// has changed it since. Without it, whatever differs from what is stored
	// counts as changed by them.
	Base *editors.Review
	// Caller is their user id.
	Caller string
	// Editor: they may change suggestions, and close, move and remove anybody's
	// comments.
	Editor bool
	// Now is the time, in Unix seconds.
	Now int64
	// User answers the id of the user that id names, "" for none.
	User func(id string) (string, error)
}

// Refused is a request that asks for something its sender may not do, or that
// cannot be done. It names each such thing.
type Refused struct{ Reasons []string }

func (r *Refused) Error() string { return strings.Join(r.Reasons, "; ") }

// kinds of entry.
const (
	aThread     = "comment"
	aReply      = "reply"
	aSuggestion = "suggestion"
)

// entry is where an id is used in a review.
type entry struct{ kind, thread, author string }

// entries indexes every id of r.
func entries(r editors.Review) map[string]entry {
	out := map[string]entry{}
	for _, t := range r.Comments {
		out[t.ID] = entry{aThread, t.ID, t.Author}
		for _, rp := range t.Replies {
			out[rp.ID] = entry{aReply, t.ID, rp.Author}
		}
	}
	for _, s := range r.Suggestions {
		out[s.ID] = entry{kind: aSuggestion, author: s.By}
	}
	return out
}

// Without is r without the items whose id is in ids; Removed stays.
func Without(r editors.Review, ids func(string) bool) editors.Review {
	out := editors.Review{Removed: r.Removed}
	for _, t := range r.Comments {
		if ids(t.ID) {
			continue
		}
		t.Replies = slices.DeleteFunc(slices.Clone(t.Replies), func(rp editors.ReviewReply) bool { return ids(rp.ID) })
		out.Comments = append(out.Comments, t)
	}
	for _, s := range r.Suggestions {
		if !ids(s.ID) {
			out.Suggestions = append(out.Suggestions, s)
		}
	}
	return out
}

// IDs reports whether an id names an item of r.
func IDs(r editors.Review) func(string) bool {
	in := entries(r)
	return func(id string) bool { _, ok := in[id]; return ok }
}

// Apply is what is stored once c has been carried out on stored.
//
// gone is the review a page at this path had when it was deleted, empty when
// there is none. An editor who sends an item of it brings it back as it was,
// author and times included, which is how the undo of a deletion restores a
// page's review. For anyone else its items are removed ones.
//
// The rules:
//   - a new thread or reply is by the caller; a new suggestion by whom it says,
//     if that is a user, else by the caller;
//   - a post's text is changed only by its author; a thread is closed, reopened,
//     moved or removed by its author or an editor, and a reply removed likewise;
//   - only an editor adds, changes or removes a suggestion;
//   - new and changed items get Now, or one second more than the time they had
//     when that is not earlier, so the change is the later one wherever copies
//     are merged. A reply has only the one time, and changing it moves it;
//   - removing a thread removes its replies, and a reply to a removed thread is
//     refused.
//
// **Requires:** Caller is not "" and stored holds no id twice.
// **Ensures:** changed is false when the result is stored unchanged.
// **On something not allowed:** *Refused, naming all of it.
// **On error:** User's.
func (c Change) Apply(stored, gone editors.Review) (out editors.Review, changed bool, err error) {
	a := applying{Change: c, diff: editors.Review{Removed: map[string]int64{}}, touched: map[string]bool{}}
	if c.Base != nil {
		a.base = *c.Base
	}
	live := entries(stored)
	goneIDs := entries(gone)
	maps.DeleteFunc(goneIDs, func(id string, _ entry) bool { _, ok := live[id]; return ok })
	restored := false
	if c.Editor {
		stored, restored = a.restore(stored, gone, goneIDs)
		goneIDs = nil
	}
	a.stored, a.gone, a.goneRemoved, a.at = stored, goneIDs, gone.Removed, entries(stored)

	a.threads()
	if err := a.suggestions(); err != nil {
		return editors.Review{}, false, err
	}
	a.removals()
	a.touch()
	if len(a.reasons) > 0 {
		return editors.Review{}, false, &Refused{Reasons: a.reasons}
	}
	if len(a.diff.Comments)+len(a.diff.Suggestions)+len(a.diff.Removed) == 0 && !restored {
		return stored, false, nil
	}
	out = editors.MergeReview(stored, a.diff)
	forgetOldest(out.Removed)
	return out, true, nil
}

// applying is one run of Apply. diff collects what changes.
type applying struct {
	Change
	base, stored, diff editors.Review
	at                 map[string]entry // every id stored
	gone               map[string]entry // ids that count as removed, besides stored.Removed
	goneRemoved        map[string]int64 // ids removed before the page was deleted
	touched            map[string]bool  // stored threads whose replies changed
	reasons            []string
}

func (a *applying) refuse(format string, args ...any) {
	a.reasons = append(a.reasons, fmt.Sprintf(format, args...))
}

// removed reports whether id was removed before this request.
func (a *applying) removed(id string) bool {
	if _, ok := a.stored.Removed[id]; ok {
		return true
	}
	if _, ok := a.gone[id]; ok {
		return true
	}
	_, was := a.goneRemoved[id]
	_, back := a.at[id]
	return was && !back
}

// dropped reports whether id is removed by this request.
func (a *applying) dropped(id string) bool { _, ok := a.Sent.Removed[id]; return ok }

// later is the time of a change to an item last changed at was.
func (a *applying) later(was int64) int64 { return max(a.Now, was+1) }

// free reports whether a new item may take id, and refuses it when something
// else has it.
func (a *applying) free(id, kind string) bool {
	e, ok := a.at[id]
	if ok {
		a.refuse("the %s %q has the id of a stored %s", kind, id, e.kind)
	}
	return !ok
}

// pick is a value after the caller's request: what is stored unless they
// changed it from what they read.
func pick[T comparable](read, sent, stored T) T {
	if sent == read {
		return stored
	}
	return sent
}

// restore puts the items of gone that the caller sent back into stored.
func (a *applying) restore(stored, gone editors.Review, goneIDs map[string]entry) (editors.Review, bool) {
	back := map[string]bool{} // threads and suggestions to bring back, whole
	want := func(id string) {
		if _, removed := stored.Removed[id]; removed {
			return
		}
		if e, ok := goneIDs[id]; ok {
			back[cmp.Or(e.thread, id)] = true
		}
	}
	for id := range entries(a.Sent) {
		want(id)
	}
	for id := range a.Sent.Removed {
		want(id)
	}
	live := IDs(stored)
	extra := Without(gone, func(id string) bool {
		e, ok := goneIDs[id]
		return !ok || !back[cmp.Or(e.thread, id)] || live(id)
	})
	extra.Removed = map[string]int64{}
	for id := range a.Sent.Removed {
		if at, ok := gone.Removed[id]; ok && !live(id) {
			extra.Removed[id] = at
		}
	}
	if len(extra.Comments)+len(extra.Suggestions)+len(extra.Removed) == 0 {
		return stored, false
	}
	return editors.MergeReview(stored, extra), true
}

func (a *applying) threads() {
	stored := map[string]editors.ReviewThread{}
	for _, t := range a.stored.Comments {
		stored[t.ID] = t
	}
	read := map[string]editors.ReviewThread{}
	for _, t := range a.base.Comments {
		read[t.ID] = t
	}
	for _, t := range a.Sent.Comments {
		st, known := stored[t.ID]
		switch {
		case a.dropped(t.ID):
		case a.removed(t.ID):
			for _, rp := range t.Replies {
				if !a.removed(rp.ID) && !a.dropped(rp.ID) {
					a.refuse("the reply %q is to the comment %q, which has been removed", rp.ID, t.ID)
				}
			}
		case known:
			rd, ok := read[t.ID]
			if !ok {
				rd = st
			}
			a.thread(rd, t, st)
		case a.free(t.ID, aThread):
			t.Author, t.At, t.Updated = a.Caller, a.Now, a.Now
			t.Replies = a.newReplies(t, t.At)
			for _, rp := range t.Replies {
				t.Updated = max(t.Updated, rp.At)
			}
			a.diff.Comments = append(a.diff.Comments, t)
		}
	}
}

// thread works out the change to a stored thread, from what the caller read and
// sent of it.
func (a *applying) thread(read, sent, st editors.ReviewThread) {
	next := st
	next.Text = pick(read.Text, sent.Text, st.Text)
	next.Open = pick(read.Open, sent.Open, st.Open)
	next.Anchor = pick(read.Anchor, sent.Anchor, st.Anchor)
	mine := st.Author == a.Caller
	if next.Text != st.Text && !mine {
		a.refuse("only its author may change the text of the comment %q", st.ID)
	}
	if next.Open != st.Open && !mine && !a.Editor {
		a.refuse("only its author or an editor may close or reopen the comment %q", st.ID)
	}
	if next.Anchor != st.Anchor && !mine && !a.Editor {
		a.refuse("only its author or an editor may move the comment %q", st.ID)
	}
	next.Replies = a.replies(read, sent, st)
	if next.Text != st.Text || next.Open != st.Open || next.Anchor != st.Anchor || len(next.Replies) > 0 {
		next.Updated = a.later(st.Updated)
		for _, rp := range next.Replies {
			next.Updated = max(next.Updated, rp.At)
		}
		a.diff.Comments = append(a.diff.Comments, next)
	}
}

// replies are the replies of st that change or are new.
func (a *applying) replies(read, sent, st editors.ReviewThread) []editors.ReviewReply {
	find := func(t editors.ReviewThread, id string) (editors.ReviewReply, bool) {
		i := slices.IndexFunc(t.Replies, func(rp editors.ReviewReply) bool { return rp.ID == id })
		if i < 0 {
			return editors.ReviewReply{}, false
		}
		return t.Replies[i], true
	}
	var out []editors.ReviewReply
	last := st.At
	for _, rp := range st.Replies {
		last = max(last, rp.At)
	}
	fresh := editors.ReviewThread{ID: st.ID}
	for _, rp := range sent.Replies {
		have, ok := find(st, rp.ID)
		if !ok {
			fresh.Replies = append(fresh.Replies, rp)
			continue
		}
		if a.dropped(rp.ID) {
			continue
		}
		rd, ok := find(read, rp.ID)
		if !ok {
			rd = have
		}
		text := pick(rd.Text, rp.Text, have.Text)
		if text == have.Text {
			continue
		}
		if have.Author != a.Caller {
			a.refuse("only its author may change the text of the reply %q", rp.ID)
			continue
		}
		have.Text, have.At = text, a.later(have.At)
		last = max(last, have.At)
		out = append(out, have)
	}
	return append(out, a.newReplies(fresh, last)...)
}

// newReplies are t's replies as the caller's new posts, each later than the one
// before so that they stay in the order written. last is the newest time in the
// thread.
func (a *applying) newReplies(t editors.ReviewThread, last int64) []editors.ReviewReply {
	var out []editors.ReviewReply
	for _, rp := range t.Replies {
		if a.removed(rp.ID) || a.dropped(rp.ID) || !a.free(rp.ID, aReply) {
			continue
		}
		last = a.later(last)
		out = append(out, editors.ReviewReply{ID: rp.ID, Author: a.Caller, At: last, Text: rp.Text})
	}
	return out
}

func (a *applying) suggestions() error {
	stored := map[string]editors.ReviewSuggestion{}
	for _, s := range a.stored.Suggestions {
		stored[s.ID] = s
	}
	read := map[string]editors.ReviewSuggestion{}
	for _, s := range a.base.Suggestions {
		read[s.ID] = s
	}
	for _, s := range a.Sent.Suggestions {
		if a.dropped(s.ID) || a.removed(s.ID) {
			continue
		}
		st, known := stored[s.ID]
		if !known {
			if !a.free(s.ID, aSuggestion) {
				continue
			}
			if !a.Editor {
				a.refuse("only an editor may add the suggestion %q", s.ID)
				continue
			}
			by, err := a.User(s.By)
			if err != nil {
				return err
			}
			s.By, s.At, s.Updated = cmp.Or(by, a.Caller), a.Now, a.Now
			a.diff.Suggestions = append(a.diff.Suggestions, s)
			continue
		}
		rd, ok := read[s.ID]
		if !ok {
			rd = st
		}
		next := st
		if content(s) != content(rd) {
			next.Kind, next.Text, next.Runs, next.Order, next.New = s.Kind, s.Text, s.Runs, s.Order, s.New
		}
		next.Anchor = pick(rd.Anchor, s.Anchor, st.Anchor)
		if content(next) == content(st) && next.Anchor == st.Anchor {
			continue
		}
		if !a.Editor {
			a.refuse("only an editor may change the suggestion %q", s.ID)
			continue
		}
		next.Updated = a.later(st.Updated)
		a.diff.Suggestions = append(a.diff.Suggestions, next)
	}
	return nil
}

// content is what a suggestion does, without where, by whom and when, in a form
// that can be compared.
func content(s editors.ReviewSuggestion) string {
	raw, _ := json.Marshal(editors.ReviewSuggestion{Kind: s.Kind, Text: s.Text, Runs: s.Runs, Order: s.Order, New: s.New})
	return string(raw)
}

func (a *applying) removals() {
	for _, id := range slices.Sorted(maps.Keys(a.Sent.Removed)) {
		if a.removed(id) {
			continue
		}
		e, ok := a.at[id]
		if !ok {
			// Nothing here has the id. An editor may be ahead of the save that
			// would bring it (a suggestion taken up in shared editing), so it is
			// noted; from anyone else it could only stop somebody's later item.
			if a.Editor {
				a.diff.Removed[id] = a.Now
			}
			continue
		}
		if e.kind == aSuggestion && !a.Editor {
			a.refuse("only an editor may remove the suggestion %q", id)
			continue
		}
		if e.kind != aSuggestion && !a.Editor && e.author != a.Caller {
			a.refuse("only its author or an editor may remove the %s %q", e.kind, id)
			continue
		}
		a.diff.Removed[id] = a.Now
		switch e.kind {
		case aThread:
			for other, o := range a.at {
				if _, was := a.stored.Removed[other]; o.kind == aReply && o.thread == id && !was {
					a.diff.Removed[other] = a.Now
				}
			}
		case aReply:
			a.touched[e.thread] = true
		}
	}
}

// touch gives the threads that lost a reply a new Updated.
func (a *applying) touch() {
	for _, t := range a.stored.Comments {
		_, gone := a.diff.Removed[t.ID]
		if !a.touched[t.ID] || gone || slices.ContainsFunc(a.diff.Comments, func(d editors.ReviewThread) bool { return d.ID == t.ID }) {
			continue
		}
		t.Updated, t.Replies = a.later(t.Updated), nil
		a.diff.Comments = append(a.diff.Comments, t)
	}
}

// forgetOldest keeps the newest MaxRemoved ids of removed.
func forgetOldest(removed map[string]int64) {
	if len(removed) <= MaxRemoved {
		return
	}
	ids := slices.SortedFunc(maps.Keys(removed), func(x, y string) int {
		return cmp.Or(cmp.Compare(removed[y], removed[x]), cmp.Compare(x, y))
	})
	for _, id := range ids[MaxRemoved:] {
		delete(removed, id)
	}
}
