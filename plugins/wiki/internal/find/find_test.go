package find

import (
	"reflect"
	"strings"
	"testing"
)

func TestSections(t *testing.T) {
	body := strings.Join([]string{
		"Before.", "# Bread & _rye_", "Bake.", "```sh", "# no heading", "```", "## Über uns", "Us.",
		"### max_rows", "## Über uns ##", "Again.", "#none", "# Oven",
	}, "\n")
	var got []string
	for _, s := range Sections(body) {
		got = append(got, strings.Join(append(s.Trail, s.Title), " > ")+" #"+s.ID+" "+strings.Join(s.Lines, "|"))
	}
	want := []string{
		" # Before.",
		"Bread & rye #bread--rye Bake.|```sh|# no heading|```",
		"Bread & rye > Über uns #über-uns Us.",
		"Bread & rye > Über uns > max_rows #max_rows ",
		"Bread & rye > Über uns #über-uns-1 Again.|#none",
		"Oven #oven ",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sections\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := Sections("\n# A\nb"); len(got) != 1 || got[0].Line != 2 {
		t.Errorf("a page that starts with its heading: %+v", got)
	}
}

func TestPlain(t *testing.T) {
	for in, want := range map[string]string{
		"- [x] **Bake** the [rye](/rye(2)#a), *daily*": "Bake the rye, daily",
		"| Rye | `450 g` | ![A loaf](loaf.png) |":      "Rye · 450 g · A loaf",
		"|---|:--:|":              "",
		"```go":                   "",
		"> 2) set max_rows \\* 3": "set max_rows * 3",
		"a <br> b<!-- no -->":     "a b",
		"__Hot__ _oven_":          "Hot oven",
		"1 < 2 and 3 > 2":         "1 < 2 and 3 > 2",
	} {
		if got := Plain(in); got != want {
			t.Errorf("Plain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTerm(t *testing.T) {
	for _, c := range []struct {
		typed, text, want string
	}{
		{"rick", "Rick, tricky rick rick", "<Rick>, tricky <rick> <rick>"},
		{"*rick*", "Rick, tricky", "<Rick>, t<rick>y"},
		{"über", "Über überall über", "<Über> überall <über>"},
		{"a.b", "axb a.b", "axb <a.b>"},
		{"rye bread", "Rye bread, ryebread", "<Rye bread>, ryebread"},
		{"rows", "max_rows rows", "max_rows <rows>"},
		{"aa", "aaaa aa", "aaaa <aa>"},
	} {
		term, err := NewTerm(c.typed)
		if err != nil {
			t.Fatal(err)
		}
		if got := marked(c.text, term.Marks(c.text)); got != c.want {
			t.Errorf("%q: %s, want %s", c.typed, got, c.want)
		}
	}
	for _, typed := range []string{"", " * "} {
		if _, err := NewTerm(typed); err == nil {
			t.Errorf("%q was taken", typed)
		}
	}
	w := Words("How do we bake rye-bread?")
	if got := marked("We bake how? Rye-bread, rye.", w.Marks("We bake how? Rye-bread, rye.")); got != "We <bake> how? <Rye-bread>, rye." {
		t.Errorf("words: %s", got)
	}
	for question, marks := range map[string]string{
		"How is the VHF set?": "the <VHF> radio, set it", // not "the", nor "set"
		"Is B2 the pump?":     "the VHF radio, set it",
		"The set":             "<the> VHF radio, <set> it", // better than nothing
	} {
		text := "the VHF radio, set it"
		if got := marked(text, Words(question).Marks(text)); got != marks {
			t.Errorf("%s: %s, want %s", question, got, marks)
		}
	}
	if Words("a b").In("a b") {
		t.Error("letters were looked for")
	}
}

func marked(text string, marks [][2]int) string {
	for i := len(marks) - 1; i >= 0; i-- {
		m := marks[i]
		text = text[:m[0]] + "<" + text[m[0]:m[1]] + ">" + text[m[1]:]
	}
	return text
}

func TestExcerpt(t *testing.T) {
	long := strings.Repeat("öde wörter ", 40) + "the needle here " + strings.Repeat("und mehr ", 40)
	term, _ := NewTerm("needle")
	got, marks := term.Excerpt(long, 80)
	if len(marks) != 1 || got[marks[0][0]:marks[0][1]] != "needle" || !strings.HasPrefix(got, "… ") || !strings.HasSuffix(got, " …") || len(got) > 100 || !strings.Contains(got, "wörter the needle") {
		t.Errorf("excerpt %q, marks %v", got, marks)
	}
	if got, marks := term.Excerpt("short", 80); got != "short" || marks != nil {
		t.Errorf("a short text: %q %v", got, marks)
	}
	if got, _ := term.Excerpt(strings.Repeat("ü", 100), 81); strings.ContainsRune(got, '\uFFFD') || got != strings.Repeat("ü", 40)+" …" {
		t.Errorf("one long word: %q", got)
	}
}
