package translate

import (
	"context"
	"strings"
	"testing"
)

// script answers each prompt with the next reply, the last one again and again.
func script(replies ...string) (Model, *[]string) {
	var prompts []string
	return ModelFunc(func(_ context.Context, prompt string) (string, error) {
		prompts = append(prompts, prompt)
		return replies[min(len(prompts), len(replies))-1], nil
	}), &prompts
}

func TestMask_SpanInsideASpanIsOneSpan(t *testing.T) {
	// Data in code was masked twice, and the inner marker stayed in the page.
	doc := "Write `data:image/png;base64,AAAA` or `<span class=\"icon\">menu</span>`.\n"
	masked, spans := mask(doc, Rules{})
	if len(spans) != 2 || strings.Contains(masked, "base64") {
		t.Fatalf("masked %q, spans %q", masked, spans)
	}
	if got, lost := restore(masked, spans); got != doc || len(lost) != 0 {
		t.Errorf("restored %q, lost %q", got, lost)
	}
}

func TestMask_KeepsWhatThePageWritesLikeAMarker(t *testing.T) {
	doc := "The text {{NT:7}} and `code`, and `{{NT:0}}` again.\n"
	m, _ := script("El texto {{NT:0}} y {{NT:1}}, y {{NT:2}} otra vez.\n")
	res, err := Translate(t.Context(), m, Page{Source: doc, From: "en", To: "es"})
	if want := "El texto {{NT:7}} y `code`, y `{{NT:0}}` otra vez.\n"; err != nil || res.Text != want {
		t.Errorf("got %q, %v, want %q", res.Text, err, want)
	}
}

func TestReplaceFences(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"a longer fence holds a shorter one": {"````md\n```go\nx\n```\n````\nText\n", "F\nText\n"},
		"tildes hold backquotes":             {"~~~\n```\n~~~\nText\n", "F\nText\n"},
		"never closed":                       {"Text\n```\ncode\n\nmore\n", "Text\nF\n"},
		"in a list":                          {"- a\n  ```\n  x\n  ```\n- b\n", "- a\n  F\n- b\n"},
		"code on one line is no fence":       {"Use ```x``` here\n", "Use ```x``` here\n"},
		"two blocks":                         {"```\na\n```\nmid\n```\nb\n```", "F\nmid\nF"},
	} {
		if got := replaceFences(tc.doc, func(string) string { return "F" }); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestCheck_LinkAtTheVeryStart(t *testing.T) {
	got := Damaging(Check("[Tides](/tides) today\n", "[Mareas](/invented) hoy\n", Rules{Lang: "es"}))
	if len(got) == 0 {
		t.Error("an invented address in the first word of the page was not reported")
	}
}

func TestTranslate_RepairThatLosesASpanIsRefused(t *testing.T) {
	// The first reply loses a list item, the next ones the code: only the first loss was
	// looked for in a reply to a complaint.
	src := "- Run `tide` now\n- Go home today\n"
	m, prompts := script("- Ejecute {{NT:0}} ahora\n", "- Ejecute la marea ahora\n- Vaya a casa hoy\n")
	if res, err := Translate(t.Context(), m, Page{Source: src, From: "en", To: "es"}); err == nil {
		t.Errorf("written without its code: %q", res.Text)
	}
	if len(*prompts) != 3 {
		t.Errorf("asked %d times, want 3", len(*prompts))
	}
}

func TestUpdate_DoubledMarkerDoesNotHideALostOne(t *testing.T) {
	base := Base{"One.\n\nTwo `a` and `b`.\n\nThree.\n", "Uno.\n\nDos `a` y `b`.\n\nTres.\n"}
	src := "One.\n\nTwo `a` or `b`.\n\nThree.\n"
	m, _ := script("Dos {{NT:0}} o {{NT:0}}.", "Dos {{NT:0}} o {{NT:1}}.")
	res, err := Translate(t.Context(), m, Page{Source: src, From: "en", To: "es", Base: base})
	if want := "Uno.\n\nDos `a` o `b`.\n\nTres.\n"; err != nil || res.Text != want {
		t.Errorf("got %q, %v, want %q", res.Text, err, want)
	}
}

func TestUpdate_FollowsTheGuidanceOnItalics(t *testing.T) {
	guidance := "italics: keep\n\n## Preferred terms\n\n| Term | Spanish |\n| --- | --- |\n| Logbook | Diario |\n"
	base := Base{"One.\n\nOpen *Logbook*.\n\nThree.\n", "Uno.\n\nAbra *Diario*.\n\nTres.\n"}
	m, prompts := script("Cierre *Diario*.")
	res, err := Translate(t.Context(), m, Page{
		Source: "One.\n\nClose *Logbook*.\n\nThree.\n", From: "en", To: "es", Guidance: guidance, Base: base,
	})
	if err != nil || !strings.Contains(res.Text, "Cierre *Diario*.") || len(res.Issues) != 0 {
		t.Errorf("got %q, %v, issues %v", res.Text, err, res.Issues)
	}
	if !strings.Contains((*prompts)[0], "Close *Logbook*.") {
		t.Error("the term the guidance translates was kept from the model")
	}
}

func TestTranslate_ItalicsAreTranslatedUnlessTheGuidanceKeepsThem(t *testing.T) {
	src := "Never *moor* here.\n"
	m, prompts := script("Nunca *amarre* aquí.\n")
	if _, err := Translate(t.Context(), m, Page{Source: src, From: "en", To: "es"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains((*prompts)[0], "*moor*") {
		t.Error("without guidance italics are text like any other")
	}
	m, prompts = script("Nunca {{NT:0}} aquí.\n")
	res, err := Translate(t.Context(), m, Page{Source: src, From: "en", To: "es", Guidance: "Do not translate terms in *italics*.\n"})
	if err != nil || res.Text != "Nunca *moor* aquí.\n" || strings.Contains((*prompts)[0], "*moor*") {
		t.Errorf("got %q, %v", res.Text, err)
	}
}

func TestTranslate_ReplyWithoutTextIsRefused(t *testing.T) {
	src := "---\ntitle: Tides\n---\n\nHigh water at noon.\n"
	for _, reply := range []string{"", "---\ntitle: Mareas\n---\n"} {
		m, _ := script(reply)
		if res, err := Translate(t.Context(), m, Page{Source: src, From: "en", To: "es"}); err == nil {
			t.Errorf("reply %q: written as %q", reply, res.Text)
		}
	}
}

func TestShorten_KeepsCharactersWhole(t *testing.T) {
	if got := shorten("aéé", 4); got != "aé…" {
		t.Errorf("got %q", got)
	}
}

func TestLocalImages(t *testing.T) {
	doc := "![a](images/pier.png) ![b](./pier.jpg \"width=20\") ![c](/static/x.png) ![d](../up.png)\n" +
		"![e](https://example.com/y.png) ![f](icon:menu) ![g](notes.pdf) ![a](images/pier.png)\n\n" +
		"```\n![h](code.png)\n```\n\n[ref]: chart.svg\n"
	if got := strings.Join(LocalImages(doc), " "); got != "chart.svg images/pier.png pier.jpg" {
		t.Errorf("got %q", got)
	}
}
