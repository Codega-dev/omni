package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"example.com/omni/gen/ir"
)

const (
	mentionsTable      = "TicketCommentMentions"
	notificationsTable = "Notifications"
	mentionExcerptLen  = 140
)

// mentionLink matches a GLFM link whose destination is user:<uuid>, the
// form a mention takes: [@Display Name](user:<uuid>). The label must start
// with '@' and hold no ']' or newline; anything else is not a mention.
var mentionLink = regexp.MustCompile(`\[@[^\]\n]*\]\(user:([0-9A-Fa-f-]{36})\)`)

// ParseMentions returns the distinct user ids a comment body mentions, in
// first-appearance order, as canonical lower-case UUIDs. A link whose
// destination is not a valid UUID, or whose label lacks the '@', is not a
// mention and is ignored.
func ParseMentions(body string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range mentionLink.FindAllStringSubmatch(body, -1) {
		id, err := uuid.Parse(m[1])
		if err != nil {
			continue
		}
		s := id.String()
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// registerCommentMentions keeps TicketCommentMentions in step with the
// comment body and notifies each newly mentioned user once. Each inserted
// or deleted mention row is published as a table event
// (ticketcommentmentions.inserted / .deleted). It runs after create and
// after update; an unchanged body re-derives the same set and so adds no
// row, no notice and no event.
func registerCommentMentions(s ir.Schema, ds DataSource, h *Hooks) {
	mentions, ok := s.Tables[mentionsTable]
	if !ok {
		return
	}
	m := mentionSync{s: s, ds: ds, mentions: mentions}
	h.AfterCreate(commentsTable, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		return m.sync(ctx, row)
	})
	h.AfterUpdate(commentsTable, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		return m.sync(ctx, row)
	})
}

type mentionSync struct {
	s        ir.Schema
	ds       DataSource
	mentions ir.TableDef
}

// sync re-derives the comment's mention rows from its body: rows of users
// no longer mentioned and duplicate rows are deleted, each newly mentioned
// user gets a row. Every inserted or deleted row is published as a table
// event; a failed publish never fails the write.
func (m mentionSync) sync(ctx context.Context, row map[string]any) error {
	commentID := ownerIDString(row["id"])
	if commentID == "" {
		return nil
	}
	body, _ := row["body"].(string)
	want := ParseMentions(body)

	existing, err := m.ds.List(ctx, m.mentions, AllColumns(m.mentions), ListOptions{Filter: map[string]any{"comment_id": commentID}})
	if err != nil {
		return fmt.Errorf("comment mentions: read rows: %w", err)
	}
	have := map[string]bool{}
	wantSet := map[string]bool{}
	for _, u := range want {
		wantSet[u] = true
	}
	for _, r := range existing {
		uid := strings.ToLower(ownerIDString(r["user_id"]))
		if !wantSet[uid] || have[uid] {
			if err := m.ds.Delete(ctx, m.mentions, r["id"]); err != nil {
				return fmt.Errorf("comment mentions: remove row: %w", err)
			}
			maybePublishEvent(ctx, m.ds, m.mentions, "deleted", r)
			continue
		}
		have[uid] = true
	}
	var fresh []string
	for _, uid := range want {
		if have[uid] {
			continue
		}
		vals := map[string]any{"comment_id": commentID, "user_id": uid}
		if g := ownerIDString(row["group_id"]); g != "" {
			vals["group_id"] = g
		}
		inserted, err := m.ds.Insert(ctx, m.mentions, vals, AllColumns(m.mentions))
		if err != nil {
			return fmt.Errorf("comment mentions: insert row: %w", err)
		}
		maybePublishEvent(ctx, m.ds, m.mentions, "inserted", inserted)
		fresh = append(fresh, uid)
	}
	if len(fresh) == 0 {
		return nil
	}
	m.notify(ctx, row, fresh)
	return nil
}

// notify inserts one Notifications row per newly mentioned user who is an
// enabled human member of the ticket's group and not the author. It is
// best-effort: the comment is already stored, so a lookup or insert
// failure never fails the write.
func (m mentionSync) notify(ctx context.Context, row map[string]any, users []string) {
	notes, ok := m.s.Tables[notificationsTable]
	usersT, okU := m.s.Tables["Users"]
	members, okM := m.s.Tables["Memberships"]
	tickets, okT := m.s.Tables[ir.TicketAnchorTable]
	if !ok || !okU || !okM || !okT {
		return
	}
	ticketID := ownerIDString(row["ticket_id"])
	ticket, err := m.ds.GetByID(ctx, tickets, []string{"id", "title", "group_id"}, ticketID)
	if err != nil || ticket == nil {
		return
	}
	ticketGroup := ownerIDString(ticket["group_id"])
	author := strings.ToLower(ownerIDString(row["author_id"]))
	authorName := m.authorName(ctx, usersT, row)
	commentID := ownerIDString(row["id"])
	body, _ := row["body"].(string)

	for _, uid := range users {
		if uid == author {
			continue
		}
		u, err := m.ds.GetByID(ctx, usersT, []string{"id", "kind", "disabled"}, uid)
		if err != nil || u == nil {
			continue
		}
		if kind := fmt.Sprint(u["kind"]); kind != "human" {
			continue
		}
		if disabled, _ := u["disabled"].(bool); disabled {
			continue
		}
		ms, err := m.ds.List(ctx, members, []string{"id"}, ListOptions{Filter: map[string]any{"user_id": uid, "group_id": ticketGroup}})
		if err != nil || len(ms) == 0 {
			continue
		}
		vals := map[string]any{
			"recipient_id":  uid,
			"scope":         "user",
			"severity":      "info",
			"title":         fmt.Sprintf("%s mentioned you on %s", authorName, fmt.Sprint(ticket["title"])),
			"body":          excerpt(body, mentionExcerptLen),
			"source":        "tickets",
			"resource_type": "ticketcomments",
			"resource_id":   commentID,
			"action_url":    fmt.Sprintf("#/tickets/%s/comments/%s", ticketID, commentID),
		}
		inserted, err := m.ds.Insert(ctx, notes, vals, AllColumns(notes))
		if err != nil {
			continue
		}
		maybePublishEvent(ctx, m.ds, notes, "inserted", inserted)
	}
}

// authorName is the display name for the notice title: the author user's
// name (or email), else the outside author's snapshot, else "Someone".
func (m mentionSync) authorName(ctx context.Context, usersT ir.TableDef, row map[string]any) string {
	if id := ownerIDString(row["author_id"]); id != "" {
		if u, err := m.ds.GetByID(ctx, usersT, []string{"id", "name", "email"}, id); err == nil && u != nil {
			for _, k := range []string{"name", "email"} {
				if v, _ := u[k].(string); v != "" {
					return v
				}
			}
		}
	}
	for _, k := range []string{"author_name", "author_address"} {
		if v, _ := row[k].(string); v != "" {
			return v
		}
	}
	return "Someone"
}

// excerpt returns the first n characters (runes) of s.
func excerpt(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
