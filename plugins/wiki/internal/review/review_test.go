package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ricochet2200/glimmer/editors"
)

const now = 1000

// rv reads a review written as JSON, with v left out.
func rv(t *testing.T, body string) editors.Review {
	t.Helper()
	r, err := Parse([]byte(`{"v":1,` + body + `}`))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return r
}

// stored is the review of the tests: a thread by ana with a reply by ben, one by
// cam, and two suggestions by ben.
const storedJSON = `"comments":[
 {"id":"c_a","anchor":{"block":"b","quote":"cold"},"author":"ana","at":100,"text":"How cold?","open":true,"replies":[{"id":"r_b","author":"ben","at":110,"text":"2 C"}],"updated":110},
 {"id":"c_c","anchor":{"block":"doc"},"author":"cam","at":120,"text":"Nice","open":true,"replies":[],"updated":120}],
 "suggestions":[
 {"id":"s_i","kind":"ins","anchor":{"block":"b","before":"x"},"text":"warm ","by":"ben","at":130,"updated":130},
 {"id":"s_d","kind":"del","anchor":{"block":"b","quote":"old"},"by":"ben","at":131,"updated":131}],
 "removed":{"c_old":90,"s_old":91}`

func change(t *testing.T, caller string, editor bool, sent string) Change {
	return Change{Sent: rv(t, sent), Caller: caller, Editor: editor, Now: now, User: func(id string) (string, error) {
		if id == "ana" || id == "ben" || id == "cam" {
			return id, nil
		}
		return "", nil
	}}
}

// thread and reply find an item of r, failing the test when it is gone.
func thread(t *testing.T, r editors.Review, id string) editors.ReviewThread {
	t.Helper()
	for _, c := range r.Comments {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no comment %s in %+v", id, r.Comments)
	return editors.ReviewThread{}
}

func suggestion(t *testing.T, r editors.Review, id string) editors.ReviewSuggestion {
	t.Helper()
	for _, s := range r.Suggestions {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no suggestion %s in %+v", id, r.Suggestions)
	return editors.ReviewSuggestion{}
}

func apply(t *testing.T, c Change, stored editors.Review) editors.Review {
	t.Helper()
	out, _, err := c.Apply(stored, editors.Review{})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func asJSON(r editors.Review) string {
	raw, _ := json.Marshal(r)
	return string(raw)
}

// TestApply_WhoMayChangeWhat is the table of the rules: each request alone, as
// its author, as another reader and as an editor.
func TestApply_WhoMayChangeWhat(t *testing.T) {
	const threadA = `"comments":[{"id":"c_a","anchor":{"block":"b","quote":"cold"},"author":"ana","at":100,"text":"How cold?","open":true,"replies":[{"id":"r_b","author":"ben","at":110,"text":"2 C"}],"updated":110}]`
	edit := func(old, new string) string {
		if !strings.Contains(threadA, old) {
			t.Fatalf("no %s", old)
		}
		return strings.Replace(threadA, old, new, 1)
	}
	const cam, ana = "cam", "ana"
	for _, c := range []struct {
		name, sent             string
		author, reader, editor bool // may they?
		id                     string
	}{
		{"thread text", edit("How cold?", "How warm?"), true, false, false, "c_a"},
		{"thread closed", edit(`"open":true`, `"open":false`), true, false, true, "c_a"},
		{"thread moved", edit(`"quote":"cold"`, `"quote":"other"`), true, false, true, "c_a"},
		{"thread removed", `"removed":{"c_a":5}`, true, false, true, "c_a"},
		{"another's reply edited", edit("2 C", "9 C"), false, false, false, "r_b"},
		{"another's reply removed", `"removed":{"r_b":5}`, false, false, true, "r_b"},
		{"suggestion added", `"suggestions":[{"id":"s_n","kind":"ins","anchor":{"block":"b"},"text":"x","by":"ana","at":1,"updated":1}]`, false, false, true, "s_n"},
		{"suggestion changed", `"suggestions":[{"id":"s_i","kind":"ins","anchor":{"block":"b","before":"x"},"text":"hot ","by":"ben","at":130,"updated":130}]`, false, false, true, "s_i"},
		{"suggestion moved", `"suggestions":[{"id":"s_i","kind":"ins","anchor":{"block":"b","before":"y"},"text":"warm ","by":"ben","at":130,"updated":130}]`, false, false, true, "s_i"},
		{"suggestion removed", `"removed":{"s_d":5}`, false, false, true, "s_d"},
		{"everything as stored", storedJSON, true, true, true, ""},
	} {
		for who, may := range map[string]bool{ana: c.author, cam: c.reader, "editor": c.editor} {
			t.Run(c.name+"/"+who, func(t *testing.T) {
				caller := who
				if who == "editor" {
					caller = cam
				}
				stored := rv(t, storedJSON)
				before := asJSON(stored)
				out, changed, err := change(t, caller, who == "editor", c.sent).Apply(stored, editors.Review{})
				var refused *Refused
				if may && err != nil || !may && (!errors.As(err, &refused) || !strings.Contains(err.Error(), `"`+c.id+`"`)) {
					t.Fatalf("allowed %v, err %v", may, err)
				}
				if may && changed != (c.id != "") || !may && asJSON(out) != asJSON(editors.Review{}) {
					t.Errorf("changed %v, out %s", changed, asJSON(out))
				}
				if asJSON(stored) != before {
					t.Error("Apply modified what it was given")
				}
			})
		}
	}
}

// TestApply_ServerDecides: a request's authors and times are not used, whatever
// they say, and an unchanged item keeps what it has.
func TestApply_ServerDecides(t *testing.T) {
	out := apply(t, change(t, "cam", true, `"comments":[
	 {"id":"c_a","anchor":{"block":"b","quote":"cold"},"author":"eve","at":7,"text":"How cold?","open":true,"replies":[{"id":"r_b","author":"eve","at":999999,"text":"2 C"},{"id":"r_n","author":"ana","at":3,"text":"thanks"},{"id":"r_m","author":"ana","at":2,"text":"again"}],"updated":999999},
	 {"id":"c_n","anchor":{"block":"doc"},"author":"ana","at":5,"text":"New","open":true,"replies":[{"id":"r_o","author":"ben","at":9,"text":"yes"}],"updated":999999}],
	 "suggestions":[
	 {"id":"s_i","kind":"ins","anchor":{"block":"b","before":"x"},"text":"warm ","by":"ana","at":1,"updated":999999},
	 {"id":"s_1","kind":"ins","anchor":{"block":"b"},"text":"a","by":"ana","at":1,"updated":1},
	 {"id":"s_2","kind":"ins","anchor":{"block":"b"},"text":"b","by":"nobody","at":1,"updated":1}],
	 "removed":{"s_d":999999,"c_old":999999}`), rv(t, storedJSON))

	a := thread(t, out, "c_a")
	if a.Author != "ana" || a.At != 100 || len(a.Replies) != 3 || a.Replies[0] != (editors.ReviewReply{ID: "r_b", Author: "ben", At: 110, Text: "2 C"}) {
		t.Errorf("the stored thread: %+v", a)
	}
	// The two new replies keep the order they were written in.
	if n, m := a.Replies[1], a.Replies[2]; n.ID != "r_n" || n.Author != "cam" || n.At != now || m.ID != "r_m" || m.At != now+1 || a.Updated < m.At {
		t.Errorf("new replies: %+v, updated %d", a.Replies, a.Updated)
	}
	if n := thread(t, out, "c_n"); n.Author != "cam" || n.At != now || n.Replies[0].Author != "cam" || n.Replies[0].At <= n.At || n.Updated > now+1 {
		t.Errorf("new thread: %+v", n)
	}
	if s := suggestion(t, out, "s_i"); s.By != "ben" || s.At != 130 || s.Updated != 130 {
		t.Errorf("unchanged suggestion: %+v", s)
	}
	if s := suggestion(t, out, "s_1"); s.By != "ana" || s.At != now || s.Updated != now {
		t.Errorf("a suggestion of a co-editor: %+v", s)
	}
	if s := suggestion(t, out, "s_2"); s.By != "cam" {
		t.Errorf("a suggestion of nobody known: %+v", s)
	}
	if out.Removed["s_d"] != now || out.Removed["c_old"] != 90 {
		t.Errorf("removed = %v", out.Removed)
	}
}

// TestApply_LaterEvenWithinASecond: every change is later than the one before,
// so a merge of old and new copies always ends with the new one.
func TestApply_LaterEvenWithinASecond(t *testing.T) {
	cur := rv(t, `"comments":[{"id":"c","anchor":{"block":"doc"},"author":"ana","at":1000,"text":"0","open":true,"replies":[{"id":"r","author":"ana","at":1000,"text":"0"}],"updated":1000}],"suggestions":[{"id":"s","kind":"ins","anchor":{"block":"b"},"text":"0","by":"ana","at":1000,"updated":1000}]`)
	// The texts go up and then down: on a tie the merge takes the copy that sorts
	// last, which would hide a time that did not move in one direction.
	for _, text := range []string{"1", "2", "3", "2", "1"} {
		next := apply(t, change(t, "ana", true, `"comments":[{"id":"c","anchor":{"block":"doc"},"text":"`+text+`","open":true,"replies":[{"id":"r","text":"`+text+`"}]}],"suggestions":[{"id":"s","kind":"ins","anchor":{"block":"b"},"text":"`+text+`"}]`), cur)
		for _, m := range []editors.Review{editors.MergeReview(cur, next), editors.MergeReview(next, cur)} {
			if c := thread(t, m, "c"); c.Text != text || c.Replies[0].Text != text || suggestion(t, m, "s").Text != text {
				t.Fatalf("change %s lost to the older copy: %s", text, asJSON(m))
			}
		}
		if next.Comments[0].At != 1000 || next.Suggestions[0].At != 1000 {
			t.Errorf("a change moved the time an item was made: %s", asJSON(next))
		}
		cur = next
	}
}

// TestApply_Removed: leaving out is not removing, removed ids stay removed, and
// removing a thread takes its replies.
func TestApply_Removed(t *testing.T) {
	stored := rv(t, storedJSON)
	out, changed, err := change(t, "cam", true, `"comments":[]`).Apply(stored, editors.Review{})
	if err != nil || changed || asJSON(out) != asJSON(stored) {
		t.Errorf("an empty request: %v %v %s", changed, err, asJSON(out))
	}
	out = apply(t, change(t, "cam", true, `"removed":{"c_a":1,"s_i":1}`), stored)
	if len(out.Comments) != 1 || len(out.Suggestions) != 1 || out.Removed["r_b"] != now {
		t.Fatalf("after removing: %s", asJSON(out))
	}
	// A stale copy that still has everything brings nothing back.
	for _, editor := range []bool{true, false} {
		again, changed, err := change(t, "ana", editor, storedJSON).Apply(out, editors.Review{})
		if err != nil || changed || asJSON(again) != asJSON(out) {
			t.Errorf("a stale copy (editor %v): %v %v %s", editor, changed, err, asJSON(again))
		}
	}
	// A new reply to the removed thread is somebody's text: refused, not dropped.
	_, _, err = change(t, "ana", false, `"comments":[{"id":"c_a","anchor":{"block":"b"},"text":"How cold?","open":true,"replies":[{"id":"r_b","text":"2 C"},{"id":"r_z","text":"but"}]}]`).Apply(out, editors.Review{})
	if err == nil || !strings.Contains(err.Error(), `"r_z"`) || strings.Contains(err.Error(), `"r_b"`) {
		t.Errorf("a reply to a removed thread: %v", err)
	}
	// Removing a reply makes its thread later.
	out = apply(t, change(t, "ben", false, `"removed":{"r_b":1}`), stored)
	if a := thread(t, out, "c_a"); len(a.Replies) != 0 || a.Updated != now || a.Text != "How cold?" {
		t.Errorf("after removing a reply: %+v", a)
	}
	// An id nobody knows: an editor's is kept, so a late copy cannot bring it; a
	// reader's could stop somebody else's item, so it is not.
	out = apply(t, change(t, "cam", true, `"removed":{"s_new":1}`), stored)
	if out.Removed["s_new"] != now {
		t.Error("an editor's removal of an id not stored yet was not noted")
	}
	if _, changed, err := change(t, "cam", false, `"removed":{"s_new":1}`).Apply(stored, editors.Review{}); changed || err != nil {
		t.Errorf("a reader's removal of an unknown id: %v %v", changed, err)
	}
}

// TestApply_IDsCannotBeTaken: a new item with the id of another one could
// remove it later, as its author.
func TestApply_IDsCannotBeTaken(t *testing.T) {
	for _, sent := range []string{
		`"comments":[{"id":"s_i","anchor":{"block":"doc"},"text":"x","open":true,"replies":[]}]`,
		`"comments":[{"id":"r_b","anchor":{"block":"doc"},"text":"x","open":true,"replies":[]}]`,
		`"comments":[{"id":"c_c","anchor":{"block":"doc"},"text":"Nice","open":true,"replies":[{"id":"s_d","text":"x"}]}]`,
		`"comments":[{"id":"c_c","anchor":{"block":"doc"},"text":"Nice","open":true,"replies":[{"id":"r_b","text":"x"}]}]`,
		`"suggestions":[{"id":"c_a","kind":"ins","anchor":{"block":"b"},"text":"x"}]`,
	} {
		if _, _, err := change(t, "cam", true, sent).Apply(rv(t, storedJSON), editors.Review{}); err == nil || !strings.Contains(err.Error(), "has the id of a stored") {
			t.Errorf("%s: %v", sent, err)
		}
	}
}

// TestApply_Base: with the state the sender had read, what they did not touch
// never undoes what others did since, and what they did touch counts.
func TestApply_Base(t *testing.T) {
	base := rv(t, storedJSON)
	// Since then ana closed and reworded her thread, and ben his suggestion.
	cur := apply(t, change(t, "ana", false, `"comments":[{"id":"c_a","anchor":{"block":"b","quote":"cold"},"text":"How cold exactly?","open":false,"replies":[]}]`), base)
	cur = apply(t, change(t, "ben", true, `"suggestions":[{"id":"s_i","kind":"ins","anchor":{"block":"b","before":"x"},"text":"hot "}]`), cur)

	stale := change(t, "cam", false, storedJSON)
	stale.Base = &base
	if _, changed, err := stale.Apply(cur, editors.Review{}); err != nil || changed {
		t.Errorf("a reader's stale copy: changed %v, %v", changed, err)
	}
	// An editor moves the suggestion, from the same old copy.
	moved := change(t, "cam", true, strings.Replace(storedJSON, `"before":"x"`, `"before":"z"`, 1))
	moved.Base = &base
	out := apply(t, moved, cur)
	if s := suggestion(t, out, "s_i"); s.Anchor.Before != "z" || s.Text != "hot " || s.By != "ben" {
		t.Errorf("suggestion = %+v", s)
	}
	if a := thread(t, out, "c_a"); a.Open || a.Text != "How cold exactly?" {
		t.Errorf("the stale copy undid a change: %+v", a)
	}
	// Without a base, what differs is a change.
	if a := thread(t, apply(t, change(t, "ana", true, storedJSON), cur), "c_a"); !a.Open {
		t.Errorf("without a base: %+v", a)
	}
}

// TestApply_Gone: an editor who sends items of a deleted page's review back
// restores them as they were; a reader cannot.
func TestApply_Gone(t *testing.T) {
	gone := rv(t, storedJSON)
	out, changed, err := change(t, "cam", true, storedJSON).Apply(editors.Review{}, gone)
	if err != nil || !changed || asJSON(out) != asJSON(gone) {
		t.Errorf("restored %v %v:\n%s\nwant\n%s", changed, err, asJSON(out), asJSON(gone))
	}
	// Only what was sent comes back, and then the rules hold for it.
	out = apply2(t, change(t, "cam", true, `"comments":[{"id":"c_c","anchor":{"block":"doc"},"text":"Nice","open":true,"replies":[]}]`), editors.Review{}, gone)
	if len(out.Comments) != 1 || len(out.Suggestions) != 0 || out.Comments[0].At != 120 {
		t.Errorf("restored one: %s", asJSON(out))
	}
	if _, _, err := change(t, "cam", true, strings.Replace(storedJSON, "How cold?", "Forged", 1)).Apply(editors.Review{}, gone); err == nil {
		t.Error("restoring let an editor put words in ana's mouth")
	}
	if out, changed, err := change(t, "ana", false, storedJSON).Apply(editors.Review{}, gone); err != nil || changed {
		t.Errorf("a reader's old copy after the page was made again: %v %v %s", changed, err, asJSON(out))
	}
	// What had been removed before the page was deleted stays removed.
	if out := apply2(t, change(t, "cam", true, `"suggestions":[{"id":"s_old","kind":"ins","anchor":{"block":"b"},"text":"x"}]`), editors.Review{}, gone); len(out.Suggestions) != 0 {
		t.Errorf("a removed suggestion came back: %s", asJSON(out))
	}
}

func apply2(t *testing.T, c Change, stored, gone editors.Review) editors.Review {
	t.Helper()
	out, _, err := c.Apply(stored, gone)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestApply_UserLookupFails: not knowing is an error, never a wrong name.
func TestApply_UserLookupFails(t *testing.T) {
	c := change(t, "cam", true, `"suggestions":[{"id":"s","kind":"ins","anchor":{"block":"b"},"text":"x","by":"ana"}]`)
	c.User = func(string) (string, error) { return "", errors.New("down") }
	if _, _, err := c.Apply(editors.Review{}, editors.Review{}); err == nil || err.Error() != "down" {
		t.Errorf("err = %v", err)
	}
}

func TestDecode(t *testing.T) {
	many := func(n int, f string) string {
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, f, i)
		}
		return b.String()
	}
	for name, c := range map[string]struct {
		raw  string
		want error  // errors.Is
		text string // else in the message
	}{
		"newer":         {`{"v":2,"comments":[]}`, ErrVersion, ""},
		"newer, else":   {`{"v":2,"comments":"other"}`, ErrVersion, ""},
		"not JSON":      {`{"v":1`, nil, "not valid"},
		"a list":        {`[]`, nil, "not valid"},
		"no text":       {`{"v":1,"comments":[{"id":"c","text":" "}]}`, nil, "no text"},
		"no id":         {`{"v":1,"comments":[{"text":"x"}]}`, nil, "not an id"},
		"id twice":      {`{"v":1,"comments":[{"id":"c","text":"x"}],"suggestions":[{"id":"c","kind":"ins","text":"x"}]}`, nil, "twice"},
		"reply id":      {`{"v":1,"comments":[{"id":"c","text":"x","replies":[{"id":"c","text":"y"}]}]}`, nil, "twice"},
		"kind":          {`{"v":1,"suggestions":[{"id":"s","kind":"move","text":"x"}]}`, nil, "no known kind"},
		"empty insert":  {`{"v":1,"suggestions":[{"id":"s","kind":"ins"}]}`, nil, "inserts nothing"},
		"empty delete":  {`{"v":1,"suggestions":[{"id":"s","kind":"del"}]}`, nil, "deletes nothing"},
		"runs":          {`{"v":1,"suggestions":[{"id":"s","kind":"ins","text":"ab","runs":[{"text":"a"}]}]}`, nil, "not its text"},
		"nested marks":  {`{"v":1,"suggestions":[{"id":"s","kind":"ins","text":"a","runs":[{"text":"a","marks":{"x":{}}}]}]}`, nil, "not valid"},
		"removed id":    {`{"v":1,"removed":{"":1}}`, nil, "not an id"},
		"long comment":  {`{"v":1,"comments":[{"id":"c","text":"` + strings.Repeat("x", MaxComment+1) + `"}]}`, ErrTooBig, ""},
		"many comments": {`{"v":1,"comments":[` + many(MaxItems+1, `{"id":"c%d","text":"x"}`) + `]}`, ErrTooBig, ""},
		"many removed":  {`{"v":1,"removed":{` + many(MaxRemoved+1, `"c%d":1`) + `}}`, ErrTooBig, ""},
		"many bytes":    {`{"v":1,"x":"` + strings.Repeat("x", MaxBytes) + `"}`, ErrTooBig, ""},
	} {
		_, err := Decode([]byte(c.raw))
		if err == nil || c.want != nil && !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := Decode([]byte(`{"v":1,` + storedJSON + `}`)); err != nil {
		t.Error(err)
	}
}

// TestApply_ForgetsOldestRemoved: a long-lived draft does not fill up with the
// ids of what is gone.
func TestApply_ForgetsOldestRemoved(t *testing.T) {
	stored := rv(t, storedJSON)
	for i := range MaxRemoved {
		stored.Removed[fmt.Sprintf("x%d", i)] = 500
	}
	out := apply(t, change(t, "cam", true, `"removed":{"s_i":1}`), stored)
	if _, old := out.Removed["c_old"]; len(out.Removed) != MaxRemoved || out.Removed["s_i"] != now || old {
		t.Errorf("%d ids, s_i %d, the oldest kept %v", len(out.Removed), out.Removed["s_i"], old)
	}
	if _, err := Encode(out); err != nil {
		t.Error(err)
	}
}
