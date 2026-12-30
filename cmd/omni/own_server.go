package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/logtail"
	"example.com/omni/internal/pluginproto"
	"example.com/omni/plugin"
)

// The pages server_log and plugin_list (pages/), for whoever looks after the server: what it
// and each plugin have logged, and the plugins with their settings.

// serverPages fills them. It does what GET /logs and /plugins/restart do, by the same
// functions, and asks a plugin for its log and its settings as the person who asks.
type serverPages struct {
	db      adminQueryDB
	log     *logtail.Tail
	plugins *pluginStore
	kill    func(pluginID, reason string) bool
	// call is PluginHTTPHandler.Call: a plugin's handler as the caller, with their rights.
	call func(ctx context.Context, handler string, body []byte) ([]byte, error)
	// closed are the prefixes of the handlers that no client may call
	// (PluginHTTPHandler.ServerOnlyPrefixes): a plugin of theirs has no log and no settings here.
	closed []string
}

// asks reports whether the plugin's log and settings can be asked for: it is connected, and
// a client may call its handlers.
func (p serverPages) asks(r seenPlugin) bool {
	return r.Connected && !slices.ContainsFunc(p.closed, func(prefix string) bool { return strings.HasPrefix(r.Name+".", prefix) })
}

func (p serverPages) handlers() map[string]engine.OwnHandler {
	return map[string]engine.OwnHandler{
		engine.OwnPrefix + "logs.sources":     {Answer: personally(p.plugins.log, p.sources)},
		engine.OwnPrefix + "logs.read":        {Answer: personally(p.plugins.log, p.lines)},
		engine.OwnPrefix + "plugins.list":     {Answer: personally(p.plugins.log, p.list)},
		engine.OwnPrefix + "plugins.restart":  {Answer: personally(p.plugins.log, p.restart)},
		engine.OwnPrefix + "plugins.settings": {Answer: personally(p.plugins.log, p.settings)},
		engine.OwnPrefix + "plugins.set":      {Answer: personally(p.plugins.log, p.set)},
	}
}

// seenPlugin is a plugin as the list shows it.
type seenPlugin struct {
	ID, Name, Version, Status, Says, Approved string
	Connected, Enabled                        bool
	Seen                                      time.Time
}

func (p serverPages) all(ctx context.Context) ([]seenPlugin, error) {
	rows, err := p.db.Query(ctx, `SELECT id::text, name, COALESCE(version, ''), COALESCE(status::text, ''), COALESCE(status_message, ''),
		COALESCE(approved::text, ''), COALESCE(connected, false), COALESCE(enabled, false), last_seen_at FROM plugins ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []seenPlugin
	for rows.Next() {
		var r seenPlugin
		var seen *time.Time
		if err := rows.Scan(&r.ID, &r.Name, &r.Version, &r.Status, &r.Says, &r.Approved, &r.Connected, &r.Enabled, &seen); err != nil {
			return nil, err
		}
		if seen != nil {
			r.Seen = *seen
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sources are whose logs can be read: the server's, and that of each plugin that asks allows.
func (p serverPages) sources(ctx context.Context, _ auth.User, _ struct{}) (any, error) {
	all, err := p.all(ctx)
	if err != nil {
		return nil, err
	}
	out := plugin.Rows{Rows: []plugin.Row{{Key: "omni", Label: "Server"}}}
	for _, r := range all {
		if p.asks(r) {
			out.Rows = append(out.Rows, plugin.Row{Key: r.Name, Label: r.Name})
		}
	}
	out.Total = len(out.Rows)
	return out, nil
}

// lines are the last lines of a log as one text.
func (p serverPages) lines(ctx context.Context, _ auth.User, q struct {
	Of       string `json:"of"` // a plugin, or "omni" or "" for the server itself
	Contains string `json:"contains"`
	Lines    string `json:"lines"`
}) (any, error) {
	n, err := strconv.Atoi(cmp.Or(q.Lines, "0"))
	if err != nil || n < 0 {
		return nil, refusal("How many lines is not a number.")
	}
	ask := logtail.Request{Lines: n, Contains: strings.TrimSpace(q.Contains)}
	var got logtail.Answer
	if q.Of == "" || q.Of == "omni" {
		got = p.log.Read(ask)
	} else if err := p.ask(ctx, q.Of, "logs.read", ask, &got); err != nil {
		return nil, err
	}
	return map[string]any{"rows": []plugin.Row{}, "read": true, "text": strings.Join(got.Lines, "\n"), "some": len(got.Lines) > 0, "none": len(got.Lines) == 0}, nil
}

// ask calls a plugin's handler as the caller.
//
// **On error:** a refusal in words, when the plugin is away, is not one, or does not answer
// this person.
func (p serverPages) ask(ctx context.Context, name, handler string, q, out any) error {
	body, err := json.Marshal(q)
	if err != nil {
		return err
	}
	raw, err := p.call(ctx, name+"."+handler, body)
	switch {
	case errors.Is(err, engine.ErrNoHandler), errors.Is(err, engine.ErrServerOnly):
		return refusal(name + " has nothing here.")
	case errors.Is(err, engine.ErrNotAuthorized):
		return refusal("You may not do this with " + name + ".")
	case err != nil:
		return err
	}
	return json.Unmarshal(raw, out)
}

func (p serverPages) list(ctx context.Context, _ auth.User, q plugin.Window) (any, error) {
	all, err := p.all(ctx)
	if err != nil {
		return nil, err
	}
	out := struct {
		plugin.Rows
		Listed bool `json:"listed"`
	}{Listed: len(all) > 0}
	if slices.ContainsFunc(all, func(r seenPlugin) bool { return !r.Connected && time.Since(r.Seen) < time.Minute }) {
		out.Again = 3 // one that is restarting is back soon
	}
	part, total := plugin.Cut(all, q)
	out.Total, out.Rows.Rows = total, []plugin.Row{}
	for i, r := range part {
		about := "last seen " + q.Time(r.Seen).Format("2 Jan 2006, 15:04")
		if r.Version != "" {
			about = "version " + r.Version + " · " + about
		}
		state, tone := r.state()
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: r.Name, Label: r.Name, Detail: about, Record: map[string]any{
			"id": r.ID, "after": q.Offset+i > 0, "state": state, "tone": tone, "more": r.Says,
			"can_set": p.asks(r), "can_restart": r.Connected && r.Enabled && r.Approved == "approved",
			"ask": "What people do with " + r.Name + " fails until it is back, which takes a few seconds."}})
	}
	return out, nil
}

// state is how a plugin does, in a word or two, and the colour of a chip that says it.
func (r seenPlugin) state() (says, tone string) {
	switch {
	case r.Approved != "approved":
		return "Not approved", "warning"
	case !r.Enabled:
		return "Switched off", "default"
	case !r.Connected:
		return "Away", "error"
	case r.Status != "" && r.Status != "ready":
		return strings.ReplaceAll(r.Status, "-", " "), "warning"
	}
	return "Running", "success"
}

func (p serverPages) restart(ctx context.Context, _ auth.User, q struct {
	Plugin string `json:"plugin"`
	ID     string `json:"id"`
}) (any, error) {
	ip, _, _ := engine.AuditProvenance(ctx)
	if status, says := restartPlugin(ctx, p.db, p.plugins, p.kill, q.ID, ip); status != http.StatusOK {
		return nil, refusal(q.Plugin + ": " + says + ".")
	}
	return map[string]any{"message": q.Plugin + " is restarting."}, nil
}

// settings are a plugin's as rows, one a field: a secret is told to be set or not, and no
// more.
func (p serverPages) settings(ctx context.Context, _ auth.User, q struct {
	Plugin string `json:"plugin"`
}) (any, error) {
	var got pluginproto.ConfigDescribeResponse
	if err := p.ask(ctx, q.Plugin, "config.describe", struct{}{}, &got); err != nil {
		return nil, err
	}
	out := plugin.Rows{Total: len(got.Fields), Rows: []plugin.Row{}}
	for _, f := range got.Fields {
		out.Rows = append(out.Rows, settingRow(q.Plugin, f, got.Values[f.Name], got.SecretsSet[f.Name]))
	}
	return out, nil
}

func settingRow(of string, f pluginproto.ConfigField, value any, set bool) plugin.Row {
	help := []string{}
	if f.Doc != "" {
		help = append(help, f.Doc)
	}
	text, secret := settingText(value), f.Type == pluginproto.ConfigSecret
	if secret {
		text = "not set"
		if set {
			text = "set"
		}
		help = append(help, "A secret is changed where the server runs.")
	}
	if f.RestartRequired {
		help = append(help, "A change counts after a restart.")
	}
	options := f.Options
	if f.Type == pluginproto.ConfigBool {
		options = []string{"true", "false"}
	}
	choices := []plugin.Row{}
	for _, o := range options {
		choices = append(choices, plugin.Row{Key: o, Label: o})
	}
	picked := len(choices) > 0
	return plugin.Row{Key: f.Name, Label: cmp.Or(f.Label, f.Name), Detail: strings.Join(help, " "), Record: map[string]any{
		"plugin": of, "text": text, "options": choices, "picked": picked, "typed": !picked, "secret": secret, "open": !secret, "helped": len(help) > 0}}
}

// settingText is a setting's value as a field shows it.
func settingText(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// set changes one setting of a plugin, which checks it and says whether it has to restart.
func (p serverPages) set(ctx context.Context, _ auth.User, q struct {
	Plugin string `json:"plugin"`
	Name   string `json:"name"`
	Text   string `json:"text"`
	Pick   string `json:"pick"`
}) (any, error) {
	var got pluginproto.ConfigDescribeResponse
	if err := p.ask(ctx, q.Plugin, "config.describe", struct{}{}, &got); err != nil {
		return nil, err
	}
	at := slices.IndexFunc(got.Fields, func(f pluginproto.ConfigField) bool { return f.Name == q.Name })
	if at < 0 {
		return nil, refusal(q.Plugin + " has no setting " + q.Name + ".")
	}
	f := got.Fields[at]
	typed := q.Text
	if f.Type == pluginproto.ConfigBool || len(f.Options) > 0 {
		typed = q.Pick
	}
	value, err := settingValue(f, typed)
	if err != nil {
		return nil, refusal(cmp.Or(f.Label, f.Name) + " " + err.Error() + ".")
	}
	var done pluginproto.ConfigSetResponse
	if err := p.ask(ctx, q.Plugin, "config.set", pluginproto.ConfigSetRequest{Values: map[string]any{f.Name: value}}, &done); err != nil {
		return nil, err
	}
	says := "Saved."
	if done.RestartRequired {
		says = "Saved. It counts once " + q.Plugin + " is restarted."
	}
	return map[string]any{"message": says}, nil
}

// settingValue is typed text as the plugin takes it for f.
func settingValue(f pluginproto.ConfigField, typed string) (any, error) {
	var v any = typed
	var err error
	switch f.Type {
	case pluginproto.ConfigSecret:
		return nil, errors.New("is a secret, which is changed where the server runs")
	case pluginproto.ConfigBool:
		v = typed == "true"
	case pluginproto.ConfigInt:
		v, err = strconv.Atoi(strings.TrimSpace(typed))
	case pluginproto.ConfigFloat:
		v, err = strconv.ParseFloat(strings.TrimSpace(typed), 64)
	}
	if err != nil {
		return nil, errors.New("is not a number")
	}
	return v, nil
}
