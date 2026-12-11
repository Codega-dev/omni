package parser

import (
	"strings"
	"testing"

	"example.com/omni/gen/ir"
)

func mustParseChannels(t *testing.T, body string) ir.Schema {
	t.Helper()
	s, err := Parse("channels.dsl", []byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

func mustFailChannels(t *testing.T, body, want string) {
	t.Helper()
	_, err := Parse("channels.dsl", []byte(body))
	if err == nil {
		t.Fatalf("parse succeeded, want error containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to contain %q", err, want)
	}
}

// TestChannel_BlocksParseInOrderWithDefaults: three blocks, each access
// mode, a description, and the default (granted) when the line is absent.
func TestChannel_BlocksParseInOrderWithDefaults(t *testing.T) {
	s := mustParseChannels(t, `
channel Chat.* "One channel per chat room" {
  access open
}
channel git.changed {
}
channel audit.feed {
  access scoped
}
table Things {
  id uuid pk
}
`)
	if len(s.Channels) != 3 {
		t.Fatalf("channels = %d, want 3: %+v", len(s.Channels), s.Channels)
	}
	want := []ir.ChannelDef{
		{Name: "chat.*", Description: "One channel per chat room", Access: ir.ChannelOpen, Line: 2},
		{Name: "git.changed", Access: ir.ChannelGranted, Line: 5},
		{Name: "audit.feed", Access: ir.ChannelScoped, Line: 7},
	}
	for i, w := range want {
		if s.Channels[i] != w {
			t.Errorf("channel[%d] = %+v, want %+v", i, s.Channels[i], w)
		}
	}
	if _, ok := s.Tables["Things"]; !ok {
		t.Error("the table after the channel blocks was lost")
	}
}

// TestChannel_ResourceAndMatching pins the name rules the engine relies
// on: a pattern matches its family by prefix (and only its family), an
// exact name matches itself, and the resource keeps the pattern.
func TestChannel_ResourceAndMatching(t *testing.T) {
	s := mustParseChannels(t, `
channel chat.* {
}
channel chat.lobby {
  access open
}
channel git.changed {
}
`)
	cases := []struct {
		name string
		want string // declared name, or "" for undeclared
	}{
		{"chat.room42", "chat.*"},
		{"CHAT.Room42", "chat.*"},
		{"chat.lobby", "chat.lobby"}, // exact beats pattern
		{"chat.", ""},                // nothing after the prefix
		{"chatter.x", ""},            // not the family
		{"git.changed", "git.changed"},
		{"git.changed.more", ""},
		{"other", ""},
	}
	for _, c := range cases {
		got, ok := s.ChannelFor(c.name)
		if c.want == "" {
			if ok {
				t.Errorf("ChannelFor(%q) = %q, want undeclared", c.name, got.Name)
			}
			continue
		}
		if !ok || got.Name != c.want {
			t.Errorf("ChannelFor(%q) = %q (ok=%v), want %q", c.name, got.Name, ok, c.want)
		}
	}
	if r := s.Channels[0].Resource(); r != "channel:chat.*" {
		t.Errorf("Resource = %q, want channel:chat.*", r)
	}
}

// TestChannel_LongestPatternWins: nested families resolve to the most
// specific declaration.
func TestChannel_LongestPatternWins(t *testing.T) {
	s := mustParseChannels(t, `
channel app.* {
  access open
}
channel app.admin.* {
  access scoped
}
`)
	got, ok := s.ChannelFor("app.admin.alerts")
	if !ok || got.Name != "app.admin.*" {
		t.Fatalf("ChannelFor = %+v (ok=%v), want app.admin.*", got, ok)
	}
	got, _ = s.ChannelFor("app.news")
	if got.Name != "app.*" {
		t.Errorf("ChannelFor(app.news) = %q, want app.*", got.Name)
	}
}

// TestChannel_Rejections pins every malformed shape with its message.
func TestChannel_Rejections(t *testing.T) {
	cases := []struct{ dsl, want string }{
		{"channel {\n}\n", "missing a name"},
		{"channel chat.*\n", "must end with '{'"},
		{"channel * {\n}\n", "'*' may only be the last segment"},
		{"channel chat.*.x {\n}\n", "'*' may only be the last segment"},
		{"channel chat-rooms {\n}\n", "must be an identifier"},
		{"channel chat.* extra {\n}\n", "single dotted name"},
		{"channel chat.* {\n  access sometimes\n}\n", "unknown access mode"},
		{"channel chat.* {\n  access open\n  access scoped\n}\n", "more than one access line"},
		{"channel chat.* {\n  access\n}\n", "exactly one of"},
		{"channel chat.* {\n  name text\n}\n", "unknown line"},
		{"channel chat.* {\n  @scoped\n}\n", "not valid inside a channel block"},
		{"channel chat.* {\n}\nchannel CHAT.* {\n}\n", "duplicate channel"},
		{"channel chat.* {\n", "never closed"},
		{"channel chat.* {\ntable T {\n  id uuid pk\n}\n}\n", "before channel"},
		{"table T {\n  id uuid pk\nchannel chat.* {\n}\n}\n", "before table"},
	}
	for _, c := range cases {
		mustFailChannels(t, c.dsl, c.want)
	}
}

// TestSplitBlocks_SeesChannels: the fragment splitter — which the server
// uses to grant a plugin its declared vocabulary — recognises channel
// headers, dots and star included.
func TestSplitBlocks_SeesChannels(t *testing.T) {
	blocks := SplitBlocks([]byte("channel chat.* \"rooms\" {\n  access open\n}\ntable T {\n  id uuid pk\n}\n"))
	if len(blocks) != 2 || blocks[0].Kind != "channel" || blocks[0].Name != "chat.*" {
		t.Fatalf("blocks = %+v, want a channel chat.* then table T", blocks)
	}
}
