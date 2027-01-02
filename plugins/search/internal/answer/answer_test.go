package answer

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// says answers every call with the next of replies, and keeps the prompts.
func says(prompts *[]string, replies ...string) Ask {
	return func(_ context.Context, _, user string) (string, error) {
		*prompts = append(*prompts, user)
		r := replies[0]
		replies = replies[1:]
		if r == "" {
			return "", errors.New("no reply")
		}
		return r, nil
	}
}

func TestSplit(t *testing.T) {
	const q = "Do you bake rye? If so, how often?"
	for name, c := range map[string]struct {
		reply string
		want  []string
		fails bool
	}{
		"two":            {`{"parts":["Do you bake rye?"," How often do you bake rye? "]}`, []string{"Do you bake rye?", "How often do you bake rye?"}, false},
		"in a fence":     {"```json\n{\"parts\":[\"a?\",\"b?\"]}\n```", []string{"a?", "b?"}, false},
		"one reworded":   {`{"parts":["Is rye baked?"]}`, []string{q}, false},
		"twice the same": {`{"parts":["Rye?","rye?",""]}`, []string{q}, false},
		"too many":       {`{"parts":["1","2","3","4","5","6","7","8"]}`, []string{"1", "2", "3", "4", "5", "6"}, false},
		"not JSON":       {`I cannot do that.`, []string{q}, true},
		"no reply":       {"", []string{q}, true},
	} {
		var p []string
		got, err := Split(t.Context(), says(&p, c.reply), q, "")
		if !reflect.DeepEqual(got, c.want) || (err != nil) != c.fails {
			t.Errorf("%s: %q, %v; want %q", name, got, err, c.want)
		}
	}
}

// Every search gets its turn, and an item found twice is in once with both searches.
func TestInterleave(t *testing.T) {
	id := func(s string) string { return s }
	got, found := Interleave([]string{"w1", "b1", "w3"}, [][]string{{"a1", "a2"}, {"b1"}}, 4, id)
	if want := []string{"a1", "b1", "w1", "a2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("items %q, want %q", got, want)
	}
	if want := [][]int{{1}, {0, 2}, {0}, {1}}; !reflect.DeepEqual(found, want) {
		t.Errorf("found by %v, want %v", found, want)
	}
	got, found = Interleave([]string{"x", "x", "y"}, nil, 6, id)
	if !reflect.DeepEqual(got, []string{"x", "y"}) || !reflect.DeepEqual(found, [][]int{{0}, {0}}) {
		t.Errorf("one search: %q %v", got, found)
	}
}

var question = Question{
	Text: "Rye? How often?", Parts: []string{"Do you bake rye?", "How often?"},
	Passages:     []Passage{{Title: "Bread", Text: "We bake rye.", Found: []int{0, 1}}, {Title: "Oven", Text: "Hot.", Found: []int{0}}},
	Style:        "Be brief.",
	Instructions: "Mention the oven.",
}

func TestWrite(t *testing.T) {
	timing := Timing{Each: time.Minute, Again: time.Second}
	for name, c := range map[string]struct {
		reply string
		want  Answer
	}{
		"half": {
			`{"parts":[{"n":1,"status":"answered","text":"We bake rye.","sources":[1,1,9]},{"n":2,"status":"not_found"}],"answer":"We bake rye."}`,
			Answer{Partial, "We bake rye.", []int{1}, []Part{{"Do you bake rye?", true, "We bake rye.", []int{1}}, {Question: "How often?"}}},
		},
		"all, no sum": {
			`{"parts":[{"n":2,"status":"answered","text":"Daily.","sources":[2]},{"n":1,"status":"Answered","text":"Yes.","sources":[2,1]}]}`,
			Answer{High, "Yes. Daily.", []int{2, 1}, []Part{{"Do you bake rye?", true, "Yes.", []int{2, 1}}, {"How often?", true, "Daily.", []int{2}}}},
		},
		"answered without a text is not": {
			`{"parts":[{"n":1,"status":"answered","text":" "}],"answer":"Surely!"}`,
			Answer{None, "", nil, []Part{{Question: "Do you bake rye?"}, {Question: "How often?"}}},
		},
	} {
		var p []string
		got, err := Write(t.Context(), says(&p, c.reply), timing, question)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, c.want)
		}
	}
}

// The rules come after everything that people and documents wrote.
func TestPrompt(t *testing.T) {
	p := question.prompt()
	last := -1
	for _, want := range []string{
		"1. Do you bake rye?\n   (passages found for it: 1)", "2. How often?\n   (no passages found for it)",
		"[1] Bread\nWe bake rye.", "Be brief.", "Mention the oven.", Rules,
	} {
		at := strings.Index(p, want)
		if at <= last {
			t.Errorf("%q is at %d, want it after %d in\n%s", want, at, last, p)
		}
		last = at
	}
	one := question
	one.Parts, one.Style = []string{"Rye?"}, ""
	if p := one.prompt(); !strings.Contains(p, "found for it: 1, 2)") || !strings.Contains(p, DefaultStyle) {
		t.Errorf("one question: %s", p)
	}
}

// A reply that cannot be read is asked for once more, but not when the time is short, and
// an error of the model's is not asked for again.
func TestWriteAgain(t *testing.T) {
	good := `{"parts":[{"n":1,"status":"answered","text":"Yes."}]}`
	q := Question{Text: "Rye?", Parts: []string{"Rye?"}, Passages: question.Passages}
	short, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for name, c := range map[string]struct {
		ctx     context.Context
		replies []string
		asked   int
		fails   bool
	}{
		"unreadable once":  {t.Context(), []string{"Sorry", good}, 2, false},
		"unreadable twice": {t.Context(), []string{"Sorry", "{}{", good}, 2, true},
		"no time":          {short, []string{"Sorry", good}, 1, true},
		"refused":          {t.Context(), []string{"", good}, 1, true},
	} {
		var p []string
		_, err := Write(c.ctx, says(&p, c.replies...), Timing{Each: time.Hour, Again: 2 * time.Minute}, q)
		if len(p) != c.asked || (err != nil) != c.fails {
			t.Errorf("%s: asked %d times, %v", name, len(p), err)
		}
	}
	calls := 0
	slow := func(ctx context.Context, _, _ string) (string, error) {
		if calls++; calls == 1 {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return good, nil
	}
	if a, err := Write(t.Context(), slow, Timing{Each: time.Millisecond}, q); err != nil || a.Text != "Yes." {
		t.Errorf("after a try that ran out of time: %+v, %v", a, err)
	}
}
