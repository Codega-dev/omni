package plugin

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestRunUnconfigured_DropsHandlers is the safety property: a plugin that
// cannot do its job must not keep claiming WORK handlers on its way to
// reporting that. Otherwise an exclusive registration from a broken
// process would lock out a working one, and the router would dispatch
// requests to a plugin guaranteed to fail them. The conventional config
// pair is exempt (see TestUnconfigured_KeepsOnlyConfigHandlers): describe
// and set are the bootstrap path that configures a broken process back
// into service, not work anyone could route by mistake.
// testPlugin builds a Plugin with credentials that parse but never
// resolve — enough to construct subscribers without reaching a server.
func testPlugin(t *testing.T, name string) *Plugin {
	t.Helper()
	p, err := New(Credentials{Endpoint: "http://127.0.0.1:1/query", APIKey: "test-key"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.Name = name
	return p
}

func TestRunUnconfigured_DropsHandlers(t *testing.T) {
	p := testPlugin(t, "git")
	p.Handle("git.read", func(context.Context, []byte) ([]byte, error) { return nil, nil })
	p.OnEvent("filesEvents", nil, func(context.Context, Event) error { return nil })
	if p.HandlerCount() != 1 {
		t.Fatalf("setup: HandlerCount = %d, want 1", p.HandlerCount())
	}

	// Cancel immediately: Run's connection attempt is not under test, only
	// what RunUnconfigured did to the plugin's state before it.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = p.RunUnconfigured(ctx, "GIT_REPO_URL is required")

	if _, kept := p.handleFns["git.read"]; kept || p.HandlerCount() != 1 {
		t.Errorf("HandlerCount = %d after RunUnconfigured, git.read among them: %v; want only the log", p.HandlerCount(), kept)
	}
	if len(p.handlers) != 0 {
		t.Errorf("%d subscriptions survived RunUnconfigured, want 0", len(p.handlers))
	}
	if p.status != StatusNeedsConfiguration {
		t.Errorf("status = %q, want %q", p.status, StatusNeedsConfiguration)
	}
	if !strings.Contains(p.statusMessage, "GIT_REPO_URL") {
		t.Errorf("statusMessage = %q, want the reason", p.statusMessage)
	}
}

// TestRunUnconfigured_FormatsReason: the reason is what the operator GUI
// shows, so the format arguments have to land in it.
func TestRunUnconfigured_FormatsReason(t *testing.T) {
	p := testPlugin(t, "wiki")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = p.RunUnconfigured(ctx, "unknown WIKI_BACKEND %q (expected server or git)", "gti")
	if want := `unknown WIKI_BACKEND "gti" (expected server or git)`; p.statusMessage != want {
		t.Errorf("statusMessage = %q, want %q", p.statusMessage, want)
	}
}

// TestRunUnconfigured_RequiresName: an anonymous registration is never
// recorded, so there would be nowhere for the reason to land. Fail loudly
// rather than block forever reporting into the void.
func TestRunUnconfigured_RequiresName(t *testing.T) {
	p := &Plugin{}
	err := p.RunUnconfigured(context.Background(), "missing config")
	if err == nil {
		t.Fatal("RunUnconfigured with no Name returned nil, want an error")
	}
	if !strings.Contains(err.Error(), "Name") {
		t.Errorf("error = %v, want it to name the missing field", err)
	}
}

// TestHandlerConn_Status covers the wire plumbing: empty means ready, and
// a set status rides along with its reason.
func TestHandlerConn_Status(t *testing.T) {
	hc := &HandlerConn{}
	if hc.status != "" {
		t.Errorf("default status = %q, want empty (ready)", hc.status)
	}
	hc.SetStatus(StatusNeedsConfiguration, "GIT_REPO_URL is required")
	if hc.status != "needs-configuration" || hc.statusMessage != "GIT_REPO_URL is required" {
		t.Errorf("status = %q / %q", hc.status, hc.statusMessage)
	}
}
