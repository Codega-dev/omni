package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
	"example.com/omni/plugin"
)

// A plugin's settings are shown and saved by the plugin's own handlers, as the person who
// asks; a secret is neither told nor taken.
func TestServerPages_Settings(t *testing.T) {
	said := map[string]string{}
	var fails error
	p := serverPages{call: func(_ context.Context, handler string, body []byte) ([]byte, error) {
		said[handler] = string(body)
		if fails != nil {
			return nil, fails
		}
		if handler == "mail.config.set" {
			return []byte(`{"ok":true,"restart_required":true}`), nil
		}
		return json.Marshal(pluginproto.ConfigDescribeResponse{
			Fields: []pluginproto.ConfigField{{Name: "HOST", Label: "Mail server", Type: pluginproto.ConfigString, RestartRequired: true},
				{Name: "MOST", Type: pluginproto.ConfigInt}, {Name: "TLS", Type: pluginproto.ConfigBool}, {Name: "PASSWORD", Type: pluginproto.ConfigSecret}},
			Values:     map[string]any{"HOST": "mail.example.com", "MOST": 5.0, "TLS": true, "PASSWORD": "leaked"},
			SecretsSet: map[string]bool{"PASSWORD": true}})
	}}
	got, err := p.settings(t.Context(), auth.User{}, struct {
		Plugin string `json:"plugin"`
	}{"mail"})
	if err != nil {
		t.Fatal(err)
	}
	rows := got.(plugin.Rows).Rows
	for i, want := range []string{"Mail server|mail.example.com|true|false|true", "MOST|5|true|false|true", "TLS|true|false|true|true", "PASSWORD|set|true|false|false"} {
		r := rows[i].Record
		if is := fmt.Sprint(rows[i].Label, "|", r["text"], "|", r["typed"], "|", r["picked"], "|", r["open"]); is != want {
			t.Errorf("row %d = %s, want %s", i, is, want)
		}
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "leaked") {
		t.Errorf("a secret is told: %s", raw)
	}

	type asked = struct {
		Plugin string `json:"plugin"`
		Name   string `json:"name"`
		Text   string `json:"text"`
		Pick   string `json:"pick"`
	}
	for _, c := range []struct {
		q    asked
		want string // the values the plugin gets, or what is refused
	}{
		{asked{"mail", "MOST", " 7 ", ""}, `{"values":{"MOST":7}}`},
		{asked{"mail", "TLS", "", "false"}, `{"values":{"TLS":false}}`},
		{asked{"mail", "HOST", "a.example.com", ""}, `{"values":{"HOST":"a.example.com"}}`},
		{asked{"mail", "MOST", "many", ""}, "MOST is not a number."},
		{asked{"mail", "PASSWORD", "x", ""}, "PASSWORD is a secret, which is changed where the server runs."},
		{asked{"mail", "PORT", "x", ""}, "mail has no setting PORT."},
	} {
		delete(said, "mail.config.set")
		_, err := p.set(t.Context(), auth.User{}, c.q)
		if is := said["mail.config.set"]; err == nil && is != c.want || err != nil && (is != "" || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: sent %s, %v", c.q, is, err)
		}
	}
	fails = fmt.Errorf("invoke: %w", engine.ErrNotAuthorized)
	if _, err := p.set(t.Context(), auth.User{}, asked{Plugin: "mail", Name: "MOST"}); err == nil || !strings.Contains(err.Error(), "You may not do this with mail") {
		t.Errorf("without the right: %v", err)
	}
}

// A plugin whose handlers only the server may call is offered neither its log nor its settings.
func TestServerPages_Asks(t *testing.T) {
	p := serverPages{closed: []string{"auth."}}
	for name, want := range map[string]bool{"wiki": true, "authors": true, "auth": false} {
		if got := p.asks(seenPlugin{Name: name, Connected: true}); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if p.asks(seenPlugin{Name: "wiki"}) {
		t.Error("one that is away is asked")
	}
}

func TestSeenPlugin_State(t *testing.T) {
	for want, p := range map[string]seenPlugin{
		"Running":      {Approved: "approved", Enabled: true, Connected: true, Status: "ready"},
		"Away":         {Approved: "approved", Enabled: true},
		"Switched off": {Approved: "approved"},
		"Not approved": {Approved: "pending", Enabled: true, Connected: true},
		"needs access": {Approved: "approved", Enabled: true, Connected: true, Status: "needs-access"},
	} {
		if got, _ := p.state(); got != want {
			t.Errorf("%+v is %q, want %q", p, got, want)
		}
	}
}
