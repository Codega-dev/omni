package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
)

// scriptedChat stands in for the chat plugin's model: it answers every question with
// answer or err, and keeps what it was asked.
type scriptedChat struct {
	answer string
	err    error

	client *plugin.Client // whose token a question under a context carries
	asked  []string       // the user's messages
	told   string         // the system message
	bearer string
}

func (c *scriptedChat) Send(ctx context.Context, messages ...ask.Message) (string, error) {
	c.bearer = c.client.Bearer(ctx)
	c.told, c.asked = messages[0].Content.(string), append(c.asked, messages[1].Content.(string))
	return c.answer, c.err
}

func (c *scriptedChat) improver(t *testing.T, prompt string) *improver {
	t.Helper()
	c.client = omniClient(t, "http://127.0.0.1:1", "plugin-key")
	m := newImprover(nil, prompt)
	m.model = c
	return m
}

func improveText(s *server, text string) (string, error) {
	body, _ := json.Marshal(map[string]string{"text": text})
	raw, err := s.improve(plugin.WithCallerToken(context.Background(), "emma"), body)
	var out struct{ Text string }
	_ = json.Unmarshal(raw, &out)
	return out.Text, err
}

func TestImprove_AsksTheModelAsTheCaller(t *testing.T) {
	chat := &scriptedChat{answer: "\nThe valve opens.\n"}
	got, err := improveText(&server{improver: chat.improver(t, "")}, " teh valve open \n")
	if err != nil || got != "The valve opens." {
		t.Errorf("%q, %v", got, err)
	}
	if chat.bearer != "emma" || chat.asked[0] != "teh valve open" || chat.told != improvePrompt {
		t.Errorf("asked as %q: %q, told %q", chat.bearer, chat.asked, chat.told)
	}
	if _, err := improveText(&server{improver: chat.improver(t, "Only mend the spelling.")}, "teh"); err != nil || chat.told != "Only mend the spelling." {
		t.Errorf("told %q, %v", chat.told, err)
	}
}

func TestImprove_TakesOffAFenceAroundTheAnswer(t *testing.T) {
	for _, c := range []struct{ asked, answer, want string }{
		{"text", "```markdown\nBetter text.\n```", "Better text."},
		{"text", "Better.\n\n```sh\nls\n```", "Better.\n\n```sh\nls\n```"},
		{"text", "```\na\n```\n\nand\n\n```\nb\n```", "```\na\n```\n\nand\n\n```\nb\n```"},
		{"```\ncode\n```", "```\ncode\n```", "```\ncode\n```"},
	} {
		if got := unfenced(c.answer, c.asked); got != c.want {
			t.Errorf("%q: got %q, want %q", c.answer, got, c.want)
		}
	}
}

func TestImprove_SaysWhyNothingCame(t *testing.T) {
	for _, c := range []struct {
		name string
		chat scriptedChat
		text string
		want string
	}{
		{"refused", scriptedChat{err: &ask.Stop{Err: errors.New("it needs the chat_user role")}}, "x", "chat_user"},
		{"too slow", scriptedChat{err: context.DeadlineExceeded}, "x", "did not answer in time"},
		{"empty", scriptedChat{}, "x", "did not improve"},
		{"no text", scriptedChat{}, " \n", "no text"},
		{"too long", scriptedChat{}, strings.Repeat("a", maxImproveText+1), "too long"},
	} {
		got, err := improveText(&server{improver: c.chat.improver(t, "")}, c.text)
		if err == nil || got != "" || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
}

func TestImprove_SwitchedOff(t *testing.T) {
	if m := newImprover(nil, noImprove); m != nil {
		t.Fatalf("%v", m)
	}
	if _, err := improveText(&server{}, "text"); err == nil || !strings.Contains(err.Error(), "switched off") {
		t.Errorf("%v", err)
	}
	chat := &scriptedChat{}
	s := &server{improver: chat.improver(t, "")}
	if _, err := s.improve(context.Background(), []byte(`{"text":"x"}`)); err == nil || len(chat.asked) != 0 {
		t.Errorf("without a caller: %v, asked %q", err, chat.asked)
	}
}

// TestAccess_Improve proves that wiki.access offers it only where it can work.
func TestAccess_Improve(t *testing.T) {
	client, _ := canPerformServer(t) // the plugin's own key may do everything
	s, _ := wtServer(t, map[string]string{"home.md": page("Home", "")})
	s.graph = client
	ask := func(who string) bool {
		raw, err := s.access(plugin.WithCallerToken(context.Background(), who), []byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(raw), `"improve":true`)
	}
	if ask("plugin-key") {
		t.Error("offered while it is switched off")
	}
	s.improver = &improver{}
	if !ask("plugin-key") || ask("wiki_editor") {
		t.Error("not offered to who may, or offered to an editor who may not use the models")
	}
}

func TestAutolink(t *testing.T) {
	s, _ := wtServer(t, map[string]string{
		"en/_index.md":          page("Home", ""),
		"en/pump/_index.md":     page("Water pump", ""),
		"en/pump/set-up.md":     page("Set up the pump", ""),
		"en/a/checks.md":        page("Daily checks", ""),
		"en/b/checks.md":        page("Daily checks", ""),
		"en/off.md":             page("Off", ""),
		"en/me.md":              page("This page", ""),
		"de/pump/_index.md":     page("Wasserpumpe", ""),
		"en/secret.md":          "---\ntitle: Secret plan\nbookHidden: true\n---\n",
		"en/names/with sign.md": page("Names & signs", ""),
	})
	s.scope = sign.Scope{Languages: []string{"en", "de"}, DefaultLanguage: "en"}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"path": "en/me.md", "text": "Set up the pump, then the water pump, do the daily checks, turn it off, " +
		"see home, this page, the secret plan, names & signs and the Wasserpumpe."})
	raw, err := s.autolink(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Text  string
		Links int
	}
	_ = json.Unmarshal(raw, &got)
	want := "[Set up the pump](/pump/set-up/), then the [water pump](/pump/), do the daily checks, turn it off, " +
		"see home, this page, the secret plan, [names & signs](/names/with%20sign/) and the Wasserpumpe."
	if got.Text != want || got.Links != 3 {
		t.Errorf("%d links in\n%s\nwant\n%s", got.Links, got.Text, want)
	}
	if _, err := s.autolink(context.Background(), []byte(`{"text":"x","path":"../x.md"}`)); err == nil {
		t.Error("a path out of the wiki is taken")
	}
}
