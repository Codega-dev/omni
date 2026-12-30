package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/plugin"
)

// The server's own pages: screens over what belongs to omni itself and to no plugin.
// They are glimmer files in pages/ and are served as a plugin serves its own
// (docs/kb/plugins/views.md), under the name omni: a client that shows the pages of
// plugins shows these too.
//
// To add one: put <kind>.glimmer.go in cmd/omni/pages, and give the handlers that fill it
// to PluginHTTPHandler.Own in main, each with its own right (own_keys.go is one).

//go:embed pages/*.glimmer.go
var corePages embed.FS

// ownPages are the handlers that serve files, the views in its pages folder. The pages
// hold no data, so everybody who is signed in may read them; the handlers that fill
// them are not Public.
func ownPages(files fs.FS) map[string]engine.OwnHandler {
	return map[string]engine.OwnHandler{
		engine.OwnPrefix + "views.describe": {Answer: plugin.ServeShippedViews("omni", files), Public: true},
	}
}

// personally is an OwnHandler.Answer that f gives to a person: the caller themselves, with
// a credential that can do all they can. What the server's own pages show and do is an
// account's or the whole server's, so none of it is for a plugin that acts for somebody, a
// connected application, or a key made to do less than its owner, which could make itself
// a key that does more.
//
// **On error:** a *engine.PluginRPCError: refusal's text, or "internal error" for
// everything else, which is logged.
func personally[Q any](log *slog.Logger, f func(ctx context.Context, u auth.User, q Q) (any, error)) func(context.Context, []byte) ([]byte, error) {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		u, _ := auth.UserFromContext(ctx)
		if u.ID == "" || u.Kind != "human" || u.Limit != nil || u.Actor != "" || u.Client != "" || u.Audience != "" || u.GroupBound != "" {
			return nil, engine.ErrNotAuthorized
		}
		var q Q
		if len(body) > 0 {
			if err := json.Unmarshal(body, &q); err != nil {
				return nil, &engine.PluginRPCError{Code: "bad_request", Message: "the body is not the JSON this expects"}
			}
		}
		out, err := f(ctx, u, q)
		var says *engine.PluginRPCError
		switch {
		case errors.As(err, &says):
			return nil, says
		case err != nil:
			if log != nil {
				log.Error("own page", "err", err)
			}
			return nil, &engine.PluginRPCError{Code: "internal", Message: "internal error"}
		}
		return json.Marshal(out)
	}
}

// refusal is an error in words for the person who asked.
func refusal(says string) error {
	return &engine.PluginRPCError{Code: "refused", Message: says}
}

// grantOwnHandlers gives system_admin the right to call those of own that need one, as the
// registration of a plugin does for its handlers.
func grantOwnHandlers(ctx context.Context, pool *pgxpool.Pool, own map[string]engine.OwnHandler) error {
	var needed []string
	for name, h := range own {
		if !h.Public {
			needed = append(needed, "handler:"+name)
		}
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO rolepermissions (group_role_id, resource, action, effect)
		SELECT gr.id, want, 'invoke', 'allow'
		  FROM grouproles gr JOIN groups g ON g.id = gr.group_id CROSS JOIN unnest($1::text[]) AS want
		 WHERE g.path = 'system' AND gr.name = 'system_admin'
		   AND NOT EXISTS (SELECT 1 FROM rolepermissions rp WHERE rp.group_role_id = gr.id AND rp.resource = want AND rp.action = 'invoke')`, needed)
	return err
}
