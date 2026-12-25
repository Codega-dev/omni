package auth

import "testing"

// TestUserAgent pins what counts as an agent acting for a person: a
// delegated token's plugin, and an AI client signed in as the person
// (audience <origin>/mcp). Everything else is by hand.
func TestUserAgent(t *testing.T) {
	if got := (User{ID: "u1", Kind: "human", Actor: "u-plugin"}).Agent(); got != "u-plugin" {
		t.Errorf("delegated token agent = %q, want %q", got, "u-plugin")
	}
	if got := (User{ID: "u1", Kind: "human", Client: "Claude Code", Audience: "https://example.com/mcp"}).Agent(); got != "client:Claude Code" {
		t.Errorf("AI client agent = %q, want %q", got, "client:Claude Code")
	}
	if got := (User{ID: "u1", Kind: "human", Client: "Claude Code", Audience: "https://example.com/app"}).Agent(); got != "" {
		t.Errorf("app client agent = %q, want empty", got)
	}
	if got := (User{ID: "u1", Kind: "human"}).Agent(); got != "" {
		t.Errorf("session user agent = %q, want empty", got)
	}
	if got := (User{ID: "u-plugin", Kind: "plugin"}).Agent(); got != "" {
		t.Errorf("plugin on its own key agent = %q, want empty", got)
	}
}
