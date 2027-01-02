package main

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/plugin"
)

// The page access_tokens (pages/access_tokens.glimmer.go): a person's own API keys and
// the applications they connected, and for an operator the keys of everybody.

// keysPage fills it. It does what /auth/keys and /oauth/grants do, by the same functions.
type keysPage struct {
	keys   selfService
	grants *grantsHandler // nil: applications cannot be connected to this server
	// may is the check of a handler's right: whether to offer everybody's keys. It is
	// made again when they are asked for.
	may func(ctx context.Context, action, resource string) error
}

const (
	everyKeyHandler  = engine.OwnPrefix + "keys.everybody"
	revokeAnyHandler = engine.OwnPrefix + "keys.revoke_any"
)

func (p keysPage) handlers() map[string]engine.OwnHandler {
	log := p.keys.log
	return map[string]engine.OwnHandler{
		// These act on the caller's own credentials only, so they need no grant.
		engine.OwnPrefix + "keys.list":     {Answer: personally(log, p.list), Public: true},
		engine.OwnPrefix + "keys.choices":  {Answer: personally(log, p.choices), Public: true},
		engine.OwnPrefix + "keys.make":     {Answer: personally(log, p.make), Public: true},
		engine.OwnPrefix + "keys.revoke":   {Answer: personally(log, p.revoke), Public: true},
		engine.OwnPrefix + "grants.list":   {Answer: personally(log, p.apps), Public: true},
		engine.OwnPrefix + "grants.revoke": {Answer: personally(log, p.disconnect), Public: true},
		everyKeyHandler:                    {Answer: personally(log, p.everybody)},
		revokeAnyHandler:                   {Answer: personally(log, p.revokeAny)},
	}
}

// keyAccess is something a key can be made for: a name for role templates.
type keyAccess struct {
	Label string   `json:"label"`
	Roles []string `json:"roles"`
}

// keyRows asks for keys as rows. Access is what the application calls the roles it
// offers, for the words in which a key's limit is told.
type keyRows struct {
	plugin.Window
	Access []keyAccess `json:"access"`
}

// keyList answers it. Everybody says that the caller may see everybody's.
type keyList struct {
	plugin.Rows
	Listed    bool `json:"listed"`
	None      bool `json:"none"`
	Everybody bool `json:"everybody"`
}

func (p keysPage) list(ctx context.Context, u auth.User, q keyRows) (any, error) {
	keys, err := p.keys.keysOf(ctx, u)
	if err != nil {
		return nil, err
	}
	part, total := plugin.Cut(keys, q.Window)
	out := keyList{Rows: plugin.Rows{Total: total, Rows: []plugin.Row{}}, Listed: total > 0, None: total == 0,
		Everybody: p.may != nil && p.may(ctx, "invoke", "handler:"+everyKeyHandler) == nil}
	for i, k := range part {
		ask := "Programs that use “" + k.Name + "” stop working at once."
		row := q.row(k, "", ask)
		if k.Current {
			row.Record["state"], row.Record["tone"] = "In use here", "success"
			row.Record["ask"] = "You are signed in with it here, so you will have to sign in again."
		}
		row.Record["after"] = q.Offset+i > 0
		out.Rows.Rows = append(out.Rows.Rows, row)
	}
	return out, nil
}

// everyKey is a key with whose it is.
type everyKey struct {
	ownKey
	Owner string
}

// everybody lists the keys of all people and service accounts, the newest first.
func (p keysPage) everybody(ctx context.Context, _ auth.User, q keyRows) (any, error) {
	rows, err := p.keys.db.Query(ctx, `
		SELECT k.id::text, k.name, k.created_at, k.expires_at, k.last_used, k.limits,
		       COALESCE(NULLIF(u.name, ''), u.email, 'somebody'), count(*) OVER ()
		  FROM apikeys k LEFT JOIN users u ON u.id = k.user_id
		 ORDER BY k.created_at DESC, k.id
		OFFSET $1 LIMIT NULLIF($2::int, 0)`, max(q.Offset, 0), max(q.Limit, 0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := keyList{Rows: plugin.Rows{Rows: []plugin.Row{}}, Everybody: true}
	for rows.Next() {
		var k everyKey
		if err := rows.Scan(&k.ID, &k.Name, &k.CreatedAt, &k.ExpiresAt, &k.LastUsed, &k.Limits, &k.Owner, &out.Total); err != nil {
			return nil, err
		}
		row := q.row(k.ownKey, k.Owner+" · ", "“"+k.Name+"” belongs to "+k.Owner+". Programs that use it stop working at once.")
		row.Record["after"] = q.Offset+len(out.Rows.Rows) > 0
		out.Rows.Rows = append(out.Rows.Rows, row)
	}
	out.Listed, out.None = out.Total > 0, out.Total == 0
	return out, rows.Err()
}

// row is a key as both lists show it: whose begins the line about it, and ask is the
// question before it is revoked.
func (q keyRows) row(k ownKey, whose, ask string) plugin.Row {
	when := func(t time.Time) string { return q.Time(t).Format("2 Jan 2006, 15:04") }
	about := []string{whose + limitWords(k.Limits, q.Access), "made " + when(k.CreatedAt)}
	if k.LastUsed != nil {
		about = append(about, "last used "+when(*k.LastUsed))
	} else {
		about = append(about, "never used")
	}
	record := map[string]any{"ask": ask, "state": "", "tone": "default"}
	switch {
	case k.ExpiresAt == nil:
		about = append(about, "does not expire")
	case k.ExpiresAt.Before(time.Now()):
		about = append(about, "expired "+when(*k.ExpiresAt))
		record["state"], record["tone"] = "Expired", "error"
	default:
		about = append(about, "expires "+when(*k.ExpiresAt))
	}
	return plugin.Row{Key: k.ID, Label: k.Name, Detail: strings.Join(about, " · "), Record: record}
}

// limitWords says what a key may do at most: in the application's words, else by its roles.
func limitWords(held *keyLimits, access []keyAccess) string {
	if held == nil {
		return "Everything its owner may do"
	}
	words := make([]string, len(held.Roles))
	for i, r := range held.Roles {
		words[i] = roleWords(r)
	}
	says := strings.Join(words, ", ")
	for _, a := range access {
		if slices.Equal(a.Roles, held.Roles) {
			says = a.Label
		}
	}
	switch n := len(held.Groups); n {
	case 0:
		return says
	case 1:
		return says + ", in one group"
	default:
		return says + ", in " + strconv.Itoa(n) + " groups"
	}
}

// roleWords is a role template as a person reads it.
func roleWords(template string) string {
	from, role, ok := strings.Cut(template, "/")
	if !ok {
		return template
	}
	return strings.ReplaceAll(strings.TrimPrefix(role, from+"_"), "_", " ") + " of " + from
}

// keyDays are the days that a key can be made for in the page, the usual first.
var keyDays = []int{keyDefaultDays, 30, 180, keyMaxDays}

// choices are the options of the page's two choices: how long a key lasts ("days"), and
// what it may do at most, which is what the application offers, or every role template
// of the server when it offers nothing.
func (p keysPage) choices(ctx context.Context, _ auth.User, q struct {
	Of     string      `json:"of"`
	Access []keyAccess `json:"access"`
}) (any, error) {
	out := plugin.Rows{Rows: []plugin.Row{}}
	if q.Of == "days" {
		for _, d := range keyDays {
			out.Rows = append(out.Rows, plugin.Row{Key: strconv.Itoa(d), Label: "In " + strconv.Itoa(d) + " days"})
		}
	} else {
		if len(q.Access) == 0 {
			var templates []string
			if err := p.keys.db.QueryRow(ctx,
				`SELECT COALESCE(array_agg(DISTINCT template ORDER BY template), '{}') FROM grouproles WHERE template <> ''`).Scan(&templates); err != nil {
				return nil, err
			}
			for _, t := range templates {
				q.Access = append(q.Access, keyAccess{Label: roleWords(t), Roles: []string{t}})
			}
		}
		for _, a := range q.Access {
			out.Rows = append(out.Rows, plugin.Row{Key: strings.Join(a.Roles, " "), Label: a.Label})
		}
	}
	out.Total = len(out.Rows)
	return out, nil
}

// make makes a key for the caller. The key is in the answer and nowhere else.
func (p keysPage) make(ctx context.Context, u auth.User, q struct {
	Name   string `json:"name"`
	Access string `json:"access"` // role templates, separated by spaces
	Days   string `json:"days"`
}) (any, error) {
	if strings.TrimSpace(q.Name) == "" {
		return nil, refusal("Say what it is for, so that you know it again.")
	}
	days, err := strconv.Atoi(cmp.Or(q.Days, "0"))
	if err != nil {
		return nil, refusal("Choose for how many days it lasts.")
	}
	ip, _, _ := engine.AuditProvenance(ctx)
	k, raw, err := p.keys.issueOwn(ctx, u, makeKeyRequest{Name: q.Name, Days: days, Roles: strings.Fields(q.Access)}, ip)
	var wrong wrongKey
	if errors.As(err, &wrong) {
		return nil, refusal(wrong.Error())
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": k.ID, "key": raw, "made": true}, nil
}

type keyID struct {
	ID string `json:"id"`
}

func (p keysPage) revoke(ctx context.Context, u auth.User, q keyID) (any, error) {
	ip, _, _ := engine.AuditProvenance(ctx)
	found, err := p.keys.revokeOwn(ctx, u, q.ID, ip)
	return gone(found, err)
}

// revokeAny deletes somebody's key.
func (p keysPage) revokeAny(ctx context.Context, u auth.User, q keyID) (any, error) {
	var name, owner string
	err := p.keys.db.QueryRow(ctx, `
		DELETE FROM apikeys k WHERE k.id::text = $1
		RETURNING k.name, COALESCE((SELECT email FROM users WHERE id = k.user_id), '')`, q.ID).Scan(&name, &owner)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return gone(false, nil)
		}
		return nil, err
	}
	ip, _, _ := engine.AuditProvenance(ctx)
	auditAdmin(ctx, p.keys.db, p.keys.log, adminAuditEvent{Action: "apikey.revoke", ResourceType: "apikeys", ResourceID: q.ID,
		Message: "revoked by an operator: " + name + " of " + cmp.Or(owner, "nobody"), Source: "admin", RequestIP: ip, ActorID: u.ID, ActorKind: u.Kind})
	return gone(true, nil)
}

// apps lists the applications that the caller connected.
func (p keysPage) apps(ctx context.Context, u auth.User, q plugin.Window) (any, error) {
	out := keyList{Rows: plugin.Rows{Rows: []plugin.Row{}}}
	if p.grants == nil {
		return out, nil
	}
	grants, err := p.grants.grantsOf(ctx, u)
	if err != nil {
		return nil, err
	}
	when := func(t time.Time) string { return q.Time(t).Format("2 Jan 2006, 15:04") }
	part, total := plugin.Cut(grants, q)
	for i, g := range part {
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: g.ID, Label: g.Client,
			Detail: "Connected " + when(g.CreatedAt) + " · last used " + when(g.LastRefresh) + " · until " + when(g.ExpiresAt),
			Record: map[string]any{"after": q.Offset+i > 0, "ask": g.Client + " can no longer use this server as you. You can connect it again."}})
	}
	out.Total, out.Listed = total, total > 0
	return out, nil
}

func (p keysPage) disconnect(ctx context.Context, u auth.User, q keyID) (any, error) {
	if p.grants == nil {
		return gone(false, nil)
	}
	ip, _, _ := engine.AuditProvenance(ctx)
	found, err := p.grants.revokeOwn(ctx, u, q.ID, ip)
	return gone(found, err)
}

// gone is the answer to who revoked something. Somebody else's and none look the same.
func gone(found bool, err error) (any, error) {
	if err == nil && !found {
		err = refusal("It is not there any more.")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"message": "Revoked."}, nil
}
