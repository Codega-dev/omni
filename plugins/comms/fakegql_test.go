package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// fakeGQL is an in-memory stand-in for the plugin client: it answers the
// queries the thread store and inbox issue and records every mutation
// input, in call order, under the mutation's field name.
type fakeGQL struct {
	mu sync.Mutex
	// messages seeds the thread store: message-id → row.
	messages map[string]map[string]string
	// contacts seeds commContacts: address → id.
	contacts map[string]string
	// contactRows seeds contact lookups by id.
	contactRows map[string]map[string]string
	// notifications seeds notification loads by id.
	notifications map[string]map[string]any
	// tickets seeds the ticket queries: id → row fields (groupId, title, ownerEmail…).
	tickets map[string]map[string]any
	// comments seeds comment loads by id.
	comments map[string]map[string]any
	// mailboxes seeds commMailboxes rows by group id ("" = any).
	mailboxes []map[string]any
	// users seeds user lookups by id.
	users map[string]map[string]any
	// failMutation makes any mutation whose text contains the key fail.
	failMutation map[string]error

	created map[string][]map[string]any
	n       int
}

func newFakeGQL() *fakeGQL {
	return &fakeGQL{
		messages: map[string]map[string]string{}, contacts: map[string]string{}, notifications: map[string]map[string]any{}, contactRows: map[string]map[string]string{},
		tickets: map[string]map[string]any{}, comments: map[string]map[string]any{},
		users: map[string]map[string]any{}, created: map[string][]map[string]any{},
	}
}

func (f *fakeGQL) inputs(field string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created[field]
}

func (f *fakeGQL) Execute(ctx context.Context, q string, vars map[string]any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) (json.RawMessage, error) { return json.Marshal(v) }
	if strings.HasPrefix(strings.TrimSpace(q), "mutation") {
		for k, err := range f.failMutation {
			if strings.Contains(q, k) {
				return nil, err
			}
		}
		field := mutationField(q)
		in, _ := vars["in"].(map[string]any)
		if in == nil {
			in, _ = vars["input"].(map[string]any)
		}
		if field == "updateCommMessages" {
			for _, r := range f.messages {
				if r["id"] == vars["id"] {
					for k, v := range in {
						r[k], _ = v.(string)
					}
				}
			}
		}
		if strings.HasPrefix(field, "update") {
			f.created[field] = append(f.created[field], in)
			return reply(map[string]any{field: map[string]any{"id": vars["id"]}})
		}
		if field == "createCommMessages" {
			if id, _ := in["messageId"].(string); id != "" {
				if _, dup := f.messages[id]; dup {
					return nil, fmt.Errorf("duplicate key value violates unique constraint")
				}
				row := map[string]string{}
				for k, v := range in {
					row[k], _ = v.(string)
				}
				f.messages[id] = row
			}
		}
		f.n++
		id := fmt.Sprintf("%s-%d", strings.TrimPrefix(field, "create"), f.n)
		if field == "createCommMessages" {
			if mid, _ := in["messageId"].(string); mid != "" {
				f.messages[mid]["id"] = id
			}
		}
		cp := map[string]any{"_id": id}
		for k, v := range in {
			cp[k] = v
		}
		f.created[field] = append(f.created[field], cp)
		return reply(map[string]any{field: map[string]any{"id": id}})
	}
	switch {
	case strings.Contains(q, "commMessages {"):
		var rows []map[string]string
		for id, r := range f.messages {
			row := map[string]string{"messageId": id}
			for k, v := range r {
				row[k] = v
			}
			rows = append(rows, row)
		}
		return reply(map[string]any{"commMessages": rows})
	case strings.Contains(q, "commMessages("):
		var rows []map[string]string
		for id, r := range f.messages {
			if t, ok := vars["t"].(string); ok && r["ticketId"] != t {
				continue
			}
			if k, ok := vars["k"].(string); ok && r["id"] != k && id != k {
				continue
			}
			if n, ok := vars["n"].(string); ok && r["notificationId"] != n {
				continue
			}
			row := map[string]string{"messageId": id}
			for k, v := range r {
				row[k] = v
			}
			rows = append(rows, row)
		}
		return reply(map[string]any{"commMessages": rows})
	case strings.Contains(q, "commContacts(filter: {id"):
		var rows []map[string]string
		ids, _ := vars["ids"].([]string)
		for _, id := range ids {
			if r, ok := f.contactRows[id]; ok {
				rows = append(rows, r)
			}
		}
		return reply(map[string]any{"commContacts": rows})
	case strings.Contains(q, "commContacts("):
		a, _ := vars["a"].(string)
		if id, ok := f.contacts[a]; ok {
			return reply(map[string]any{"commContacts": []any{map[string]any{"id": id}}})
		}
		return reply(map[string]any{"commContacts": []any{}})
	case strings.Contains(q, "tickets("):
		id, _ := vars["id"].(string)
		if t, ok := f.tickets[id]; ok {
			row := map[string]any{"id": id}
			for k, v := range t {
				row[k] = v
			}
			return reply(map[string]any{"tickets": []any{row}})
		}
		return reply(map[string]any{"tickets": []any{}})
	case strings.Contains(q, "ticketComments("):
		id, _ := vars["id"].(string)
		if c, ok := f.comments[id]; ok {
			return reply(map[string]any{"ticketComments": []any{c}})
		}
		return reply(map[string]any{"ticketComments": []any{}})
	case strings.Contains(q, "commMailboxes("):
		return reply(map[string]any{"commMailboxes": f.mailboxes})
	case strings.Contains(q, "notifications("):
		id, _ := vars["id"].(string)
		if n, ok := f.notifications[id]; ok {
			return reply(map[string]any{"notifications": []any{n}})
		}
		return reply(map[string]any{"notifications": []any{}})
	case strings.Contains(q, "users("):
		id, _ := vars["id"].(string)
		if u, ok := f.users[id]; ok {
			return reply(map[string]any{"users": []any{u}})
		}
		return reply(map[string]any{"users": []any{}})
	}
	return nil, fmt.Errorf("fakeGQL: unhandled query %q", q)
}

// mutationField pulls the root field name out of a mutation document.
func mutationField(q string) string {
	i := strings.Index(q, "{")
	rest := strings.TrimSpace(q[i+1:])
	end := strings.IndexAny(rest, "( {")
	return rest[:end]
}
