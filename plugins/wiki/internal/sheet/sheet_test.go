package sheet

import (
	"encoding/csv"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestFile(t *testing.T) {
	rows := []Row{
		{Question: "Which flour, and\nhow \"hot\"?", Instructions: "In one line, please", Answer: "Rye.\n\n230 degrees.",
			Sources: []Source{{Title: "Bread; rye", Path: "baking/rye.md", Cited: true}, {Title: "Oven", Path: "oven.md"}, {Title: "Old", Path: "old.md", Out: true}},
			Parts:   []Part{{"Which flour?", true}, {"For how long?", false}, {"Who?", false}},
			Asked:   &Asked{Question: "Which flour, and\nhow \"hot\"?", Instructions: "In one line, please", Style: "Rhyme."}},
		{Question: "=1+1"},
	}
	data := Write(rows, func(s Source) string { return "https://wiki.example/#/" + s.Path })
	if !strings.HasPrefix(string(data), "\ufeffQuestion,Instructions,Answer,Sources,Cited Sources,Unanswered Questions,Sheet Instructions\n") {
		t.Errorf("header: %.120q", data)
	}
	if !strings.Contains(string(data), "Oven||oven.md||https://wiki.example/#/oven.md") || strings.Contains(string(data), "old.md") || !strings.Contains(string(data), "\n\" =1+1\",") {
		t.Errorf("file:\n%s", data)
	}
	got, err := Read(data, 1000)
	if err != nil {
		t.Fatal(err)
	}
	want := []Row{
		{Question: rows[0].Question, Instructions: rows[0].Instructions, Answer: rows[0].Answer,
			Sources: []Source{{Title: "Bread, rye", Path: "baking/rye.md", Cited: true}, {Title: "Oven", Path: "oven.md"}},
			Parts:   []Part{{Question: "For how long?"}, {Question: "Who?"}}, OnlyOpen: true, Asked: rows[0].Asked},
		{Question: "=1+1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read back\n%+v\nwant\n%+v", got, want)
	}
	if got[0].Stale() || !got[1].Stale() {
		t.Error("an answered row wants an answer, or an open one none")
	}
}

func TestFile_Others(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"a list":           {"When?\n\nWhere, and\r\n\"Who, or\nwhat?\",x\n", "When?|Where|Who, or\nwhat?"},
		"with a header":    {"Questions,Notes\nWhen?,now\n", "When?"},
		"numbered":         {"No.,Question,Owner\n1,When?,Ann\n2,\"Where, then?\",Ben\n", "When?|Where, then?"},
		"semicolons":       {"No.;Question\n1;When, and how?\n2;Where?\n", "When, and how?|Where?"},
		"a semicolon only": {"Who; and when?\nWhere?\n", "Who; and when?|Where?"},
		"fewer columns":    {"Question,Instructions,Answer\nWhen?,,Now.\n", "When?"},
		"a stray quote":    {"The 5\" one?\nWhen?\n", "The 5\" one?|When?"},
		"nothing in there": {"\n\n", ""},
	} {
		rows, err := Read([]byte(c.in), 1000)
		var got []string
		for _, r := range rows {
			got = append(got, r.Question)
		}
		if err != nil || strings.Join(got, "|") != c.want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, c.want)
		}
	}
	if got := Pasted("When?\tnow\nWhere?\there\n", 1000); !reflect.DeepEqual(got, []string{"When?", "Where?"}) {
		t.Errorf("pasted %q", got)
	}
	if got := Pasted("\"One\ncell\"\n", 1000); got != nil {
		t.Errorf("one cell became %q", got)
	}
}

// The columns are known by their headings, wherever they stand, and by other names for them.
func TestFile_Headings(t *testing.T) {
	want := []Row{{Question: "When?", Answer: "At noon.", Sources: []Source{{Title: "Clock", Path: "clock.md"}}, Asked: &Asked{Question: "When?"}}, {Question: "Where?"}}
	for _, in := range []string{
		"No.,Question,Answer,Sources\n1,When?,At noon.,Clock||clock.md\n2,Where?,,\n",
		"answer;sources;QUESTIONS;Answer\nAt noon.;Clock||clock.md;When?;Never.\n;;Where?;\n",
		"Original Input,Output,Input Sources\nWhen?,At noon.,Clock||clock.md\nWhere?,,\n",
	} {
		if got, err := Read([]byte(in), 10); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v, %v", in, got, err)
		}
	}
	// Without a heading for the questions the first line is one.
	if got, _ := Read([]byte("When?,Answer\nWhere?,There.\n"), 10); len(got) != 2 || got[1].Answer != "" {
		t.Errorf("no heading: %+v", got)
	}
}

func TestRow_Stale(t *testing.T) {
	r := Row{Question: "When? ", Sources: []Source{{Title: "Oven", Path: "oven.md"}}}
	if !r.Stale() || (&Row{Question: " "}).Stale() || (&Row{Question: "When?", Answer: "By hand."}).Stale() {
		t.Error("before an answer")
	}
	a := r.Ask("s")
	r.Asked, r.Question = &a, "When?"
	if r.Stale() {
		t.Error("as it was asked")
	}
	r.Sources[0].Out = true
	if !r.Stale() {
		t.Error("a source left out changes nothing")
	}
}

// A file comes from anybody, so what it can cost has an end.
func TestRead_Hostile(t *testing.T) {
	for name, in := range map[string]string{"a workbook": "PK\x03\x04\x00\x00", "another encoding": "Caf\xe9?\n"} {
		if rows, err := Read([]byte(in), 10); err != ErrNotText || rows != nil {
			t.Errorf("%s: %v, %v", name, rows, err)
		}
	}
	if rows, err := Read([]byte(strings.Repeat("When?\n", 100)), 11); err != nil || len(rows) != 11 {
		t.Errorf("%d rows, %v", len(rows), err)
	}
	var many strings.Builder
	for i := range 100_000 {
		fmt.Fprintf(&many, "%d;", i)
	}
	file := "Question,Sources,Cited Sources,Unanswered Questions\nWhen?," + many.String() + ",x;" + many.String() + "," + strings.ReplaceAll(many.String(), ";", " | ") + "\n"
	rows, err := Read([]byte(file), 10)
	if err != nil || len(rows) != 1 || len(rows[0].Sources) != inRow || len(rows[0].Parts) != inRow {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
	if rows, _ := Read([]byte("Question,Sources\nWhen?,Oven||//elsewhere.example/x\n"), 10); rows[0].Sources[0].Path != "elsewhere.example/x" {
		t.Errorf("a source outside the wiki: %+v", rows[0].Sources)
	}
}

// A row that is kept does not keep the rest of its file.
func TestRead_KeepsOnlyTheRow(t *testing.T) {
	var many strings.Builder
	for i := range inRow {
		fmt.Fprintf(&many, "%d;", i)
	}
	long := strings.Repeat("x", 1<<20)
	heap := func() int {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int(m.HeapAlloc)
	}
	for name, file := range map[string]string{
		"a column that is not read":  "Question,Answer,Notes\nWhen?,Now.," + long,
		"more sources than are kept": "Question,Answer,Sources\nWhen?,Now.," + many.String() + long,
		"more parts than are kept":   "Question,Answer,Unanswered Questions\nWhen?,Now.," + strings.Repeat("Who? | ", inRow) + long,
		"long instructions":          "Question,Answer,Sheet Instructions\nWhen?,Now.," + long,
	} {
		var kept [][]Row
		before := heap()
		for range 20 {
			rows, err := Read([]byte(file), 10)
			if err != nil || len(rows) != 1 || rows[0].Answer != "Now." {
				t.Fatalf("%s: %d rows, %v", name, len(rows), err)
			}
			kept = append(kept, rows)
		}
		if grown := heap() - before; grown > 4<<20 {
			t.Errorf("%s: 20 rows keep %d KB", name, grown>>10)
		}
		runtime.KeepAlive(kept)
		runtime.KeepAlive(file)
	}
}

// What a spreadsheet would run as a formula is text in the file, whichever column it is in.
func TestWrite_NoFormulas(t *testing.T) {
	for _, bad := range []string{"=1+1", "+1", "-1", "@SUM(1)", "\t=1", "\r=1", "\n=1", "＝1", "＋1", "－1", "＠A"} {
		row := Row{Question: bad, Instructions: bad, Answer: bad, Sources: []Source{{Title: bad, Cited: true}},
			Parts: []Part{{Question: bad}}, Asked: &Asked{Style: bad}}
		records, err := csv.NewReader(strings.NewReader(string(Write([]Row{row}, func(Source) string { return "" })))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		for i, cell := range records[1] {
			if !strings.HasPrefix(cell, " ") {
				t.Errorf("%s is %q", sheetColumns[i], cell)
			}
		}
	}
}
